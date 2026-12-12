package billing_service

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/billing_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func boolPtr(b bool) *bool { return &b }

func TestCommerceAndRenewals_HotSwappableOneOffAndAutoRenewToggle(t *testing.T) {
	ctx := context.Background()
	h := newBillingTestHarness(t)

	// Restore globals after test.
	origOneOff := variables.BillingAllowOneOffPasses
	origToggle := variables.BillingAllowAutoRenewToggle
	t.Cleanup(func() {
		variables.BillingAllowOneOffPasses = origOneOff
		variables.BillingAllowAutoRenewToggle = origToggle
	})

	// 1. When BillingAllowOneOffPasses=false, public price catalog hides one_off passes and quote/checkout reject them.
	variables.BillingAllowOneOffPasses = false
	variables.BillingAllowAutoRenewToggle = false
	pubPrices, err := h.svc.ListPublicPrices(ctx, billing_models.ListPublicPricesRequest{Currency: billing_models.CurrencyEUR})
	require.NoError(t, err)
	assert.False(t, pubPrices.AllowOneOffPasses)
	assert.False(t, pubPrices.AllowAutoRenewToggle)
	for _, p := range pubPrices.Prices {
		assert.Equal(t, billing_models.ModeRecurring, p.Mode, "one_off passes must be hidden when BillingAllowOneOffPasses=false")
		assert.False(t, p.AutoRenewToggle)
	}

	_, errQuote := h.svc.GetQuote(ctx, 42, "FR", billing_models.QuoteRequest{
		PlanCode: PlanCodePlusPass30D, Currency: billing_models.CurrencyEUR, BankCountryCode: "FR",
	})
	require.Error(t, errQuote)
	appErr, ok := numan_error.AsAppError(errQuote)
	require.True(t, ok)
	assert.Equal(t, http.StatusForbidden, appErr.HTTPStatus)

	// Disabling auto_renew on recurring plan fails when BillingAllowAutoRenewToggle=false.
	_, errToggleOff := h.svc.CreateCheckout(ctx, 42, "FR", "iph", "uah", "alice@numan.test", billing_models.CreateCheckoutRequest{
		IdempotencyKey:  "idem-toggle-blocked",
		PlanCode:        PlanCodePlusMonthly,
		Currency:        billing_models.CurrencyEUR,
		SuccessURL:      "https://numan.app/ok",
		CancelURL:       "https://numan.app/cancel",
		BankCountryCode: "FR",
		AutoRenew:       boolPtr(false),
		Consent:         validConsent(),
	})
	require.Error(t, errToggleOff)

	// 2. Re-enable BillingAllowAutoRenewToggle=true: user opts out of auto-renewal at checkout!
	variables.BillingAllowAutoRenewToggle = true
	consentNoAuto := validConsent()
	consentNoAuto.AutoRenewalAccepted = false
	chkResp, errChk := h.svc.CreateCheckout(ctx, 42, "FR", "iph", "uah", "alice@numan.test", billing_models.CreateCheckoutRequest{
		IdempotencyKey:  "idem-toggle-optout",
		PlanCode:        PlanCodePlusMonthly,
		Currency:        billing_models.CurrencyEUR,
		SuccessURL:      "https://numan.app/ok",
		CancelURL:       "https://numan.app/cancel",
		BankCountryCode: "FR",
		AutoRenew:       boolPtr(false),
		Consent:         consentNoAuto,
	})
	require.NoError(t, errChk)
	assert.True(t, h.checkouts[chkResp.CheckoutID].DisableAutoRenew)
	require.NotEmpty(t, h.gw.checkoutCmds)
	assert.Equal(t, billing_models.ModeOneOff, h.gw.checkoutCmds[len(h.gw.checkoutCmds)-1].Mode, "auto_renew=false must send one_off mode to PSP")
	assert.Len(t, h.orders, 1, "checkout must create a unified billing.orders row")

	// Settle initial payment -> subscription activates directly as cancelled_at_period_end (no renewal!)
	// AND sends hot-swappable billing_subscription_activated email with InvoiceNumber + InvoiceURL.
	chk := h.checkouts[chkResp.CheckoutID]
	_, errSettle := h.svc.ProcessCanonicalWebhook(ctx, billing_models.CanonicalWebhookEvent{
		Version: billing_models.ContractVersionV1, EventID: "EV_OPTOUT_SETTLED", Provider: chk.Provider,
		ExternalRefID: "PM_OPTOUT_1", CheckoutRefID: chk.ExternalRefID, MandateRefID: "MD_OPTOUT_1",
		EventType: billing_models.EventPaymentSettled, AmountMinor: chk.GrossAmountMinor, Currency: billing_models.CurrencyEUR,
		BankCountryCode: "FR", OccurredAtMs: h.now.UnixMilli(),
	})
	require.NoError(t, errSettle)
	require.Len(t, h.subs, 1)
	for _, s := range h.subs {
		assert.Equal(t, billing_models.SubStatusCancelledAtPeriodEnd, s.Status)
		assert.True(t, s.CancelAtPeriodEnd)
	}
	for _, o := range h.orders {
		assert.Equal(t, billing_models.OrderStatusFulfilled, o.Status)
	}
	foundActivated := false
	for _, em := range h.emails {
		if em.Template == billingEmailTemplateActivated {
			foundActivated = true
			assert.NotEmpty(t, em.Data["InvoiceNumber"])
			assert.Contains(t, em.Data["InvoiceURL"], "/settings/billing/invoices/")
			assert.Equal(t, false, em.Data["AutoRenew"])
		}
	}
	assert.True(t, foundActivated, "expected billing_subscription_activated email with invoice link")
}

func TestCommerceAndRenewals_RecurringRenewalEngineAndHotSwappableEmail(t *testing.T) {
	ctx := context.Background()
	h := newBillingTestHarness(t)
	h.gw.chargeSyncStatus = billing_models.PayStatusSettled

	origRenewEmail := variables.BillingEmailRenewalSucceededEnabled
	t.Cleanup(func() { variables.BillingEmailRenewalSucceededEnabled = origRenewEmail })

	uid := int64(42)
	mid := int64(9001)
	h.mandates[mid] = billing_models.MandateRecord{
		ID: mid, UserID: &uid, Provider: billing_models.ProviderGoCardless,
		ExternalMandateRef: "MD_REN_9001", ExternalCustomerRef: "CU_9001",
		Status: billing_models.MandateStatusActive, BankCountryCode: "FR",
	}
	h.subs[9002] = billing_models.SubscriptionRecord{
		ID: 9002, UserID: &uid, Provider: billing_models.ProviderGoCardless,
		PlanCode: PlanCodePlusMonthly, Tier: billing_models.TierPlus, Mode: billing_models.ModeRecurring,
		Status: billing_models.SubStatusActive, MandateID: &mid,
		Currency: billing_models.CurrencyEUR, NetAmountMinor: 499, VATAmountMinor: 0, GrossAmountMinor: 499,
		VATRateBps: 0, TaxCountryCode: "FR",
		CurrentPeriodStartMs: h.now.AddDate(0, -1, 0).UnixMilli(),
		CurrentPeriodEndMs:   h.now.Add(-1 * time.Minute).UnixMilli(), // Due right now
		Version:              1,
	}

	// 1. Run ProcessRecurringRenewals -> calls ChargeMandate once, settles synchronously, extends period, emits invoice + renewal email.
	variables.BillingEmailRenewalSucceededEnabled = true
	n, err := h.svc.ProcessRecurringRenewals(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	require.Len(t, h.gw.chargeMandateCmds, 1)
	assert.Equal(t, "MD_REN_9001", h.gw.chargeMandateCmds[0].ExternalMandateRef)
	assert.Equal(t, "CU_9001", h.gw.chargeMandateCmds[0].ExternalCustomerRef)
	assert.Greater(t, h.subs[9002].CurrentPeriodEndMs, h.now.UnixMilli(), "period end must advance on renewal")
	assert.Len(t, h.invoices, 1)

	foundRenewed := false
	for _, em := range h.emails {
		if em.Template == billingEmailTemplateRenewed {
			foundRenewed = true
			assert.NotEmpty(t, em.Data["InvoiceNumber"])
			assert.Contains(t, em.Data["InvoiceURL"], "/settings/billing/invoices/")
		}
	}
	assert.True(t, foundRenewed, "expected billing_subscription_renewed email when enabled")

	// 2. Re-running ProcessRecurringRenewals immediately must be idempotent (0 new charges).
	n2, err2 := h.svc.ProcessRecurringRenewals(ctx)
	require.NoError(t, err2)
	assert.Equal(t, 0, n2)
	assert.Len(t, h.gw.chargeMandateCmds, 1)

	// 3. Hot-swap renewal email OFF -> next cycle emits NO renewal email.
	variables.BillingEmailRenewalSucceededEnabled = false
	h.emails = nil
	sub := h.subs[9002]
	sub.CurrentPeriodEndMs = h.now.Add(-2 * time.Minute).UnixMilli()
	h.subs[9002] = sub

	n3, err3 := h.svc.ProcessRecurringRenewals(ctx)
	require.NoError(t, err3)
	assert.Equal(t, 1, n3)
	assert.Empty(t, h.emails, "renewal email must NOT be sent when BillingEmailRenewalSucceededEnabled=false")
}

func TestCommerceAndRenewals_ChargebackAutoHardBanAndCheckoutBlock(t *testing.T) {
	ctx := context.Background()
	h := newBillingTestHarness(t)

	origAutoBan := variables.BillingChargebackAutoBanEnabled
	origBlockChk := variables.BillingChargebackBlockUserCheckout
	t.Cleanup(func() {
		variables.BillingChargebackAutoBanEnabled = origAutoBan
		variables.BillingChargebackBlockUserCheckout = origBlockChk
	})
	variables.BillingChargebackAutoBanEnabled = true
	variables.BillingChargebackBlockUserCheckout = true

	uid := int64(42)
	subID := int64(9101)
	payID := int64(9102)
	h.subs[subID] = billing_models.SubscriptionRecord{
		ID: subID, UserID: &uid, Provider: billing_models.ProviderGoCardless,
		PlanCode: PlanCodePlusMonthly, Tier: billing_models.TierPlus, Mode: billing_models.ModeRecurring,
		Status: billing_models.SubStatusActive, Currency: billing_models.CurrencyEUR,
		NetAmountMinor: 499, GrossAmountMinor: 499, TaxCountryCode: "FR",
		CurrentPeriodStartMs: h.now.UnixMilli(), CurrentPeriodEndMs: h.now.AddDate(0, 1, 0).UnixMilli(), Version: 1,
	}
	h.payments[payID] = billing_models.PaymentRecord{
		ID: payID, UserID: &uid, SubscriptionID: &subID, Provider: billing_models.ProviderGoCardless,
		ExternalPaymentRef: "PM_CB_9102", Status: billing_models.PayStatusSettled,
		Currency: billing_models.CurrencyEUR, NetAmountMinor: 499, GrossAmountMinor: 499,
		FXRateMicros: FXRateMicrosScale, EURNetAmountMinor: 499, TaxCountryCode: "FR",
	}

	// 1. Chargeback arrives -> revokes sub AND triggers automatic permanent hard ban!
	_, err := h.svc.ProcessCanonicalWebhook(ctx, billing_models.CanonicalWebhookEvent{
		Version: billing_models.ContractVersionV1, EventID: "EV_CB_BAN_1", Provider: billing_models.ProviderGoCardless,
		ExternalRefID: "PM_CB_9102", EventType: billing_models.EventPaymentChargeback,
		AmountMinor: 499, Currency: billing_models.CurrencyEUR, FailureReason: "MD06_SEPA_RECALL",
		OccurredAtMs: h.now.UnixMilli(),
	})
	require.NoError(t, err)
	assert.Equal(t, billing_models.SubStatusRevokedChargeback, h.subs[subID].Status)
	assert.Equal(t, []int64{42}, h.hardBannedUIDs, "chargeback must automatically trigger permanent hard ban")

	// 2. Same user attempting a new checkout (even without IBAN) is immediately blocked with 403!
	_, errChk := h.svc.CreateCheckout(ctx, 42, "FR", "iph", "uah", "alice@numan.test", billing_models.CreateCheckoutRequest{
		IdempotencyKey:  "idem-cb-retry-checkout",
		PlanCode:        PlanCodePlusMonthly,
		Currency:        billing_models.CurrencyEUR,
		SuccessURL:      "https://numan.app/ok",
		CancelURL:       "https://numan.app/cancel",
		BankCountryCode: "FR",
		Consent:         validConsent(),
	})
	require.Error(t, errChk)
	appErr, ok := numan_error.AsAppError(errChk)
	require.True(t, ok)
	assert.Equal(t, http.StatusForbidden, appErr.HTTPStatus)
	assert.Equal(t, 0, h.gw.checkoutCalls, "blocked chargeback user must never reach PSP CreateCheckout")
}

func TestCommerceAndRenewals_ExpiryRemindersPaymentsHistoryProductsAndOrders(t *testing.T) {
	ctx := context.Background()
	h := newBillingTestHarness(t)

	// 1. Expiry reminder sent once for non-renewing pass expiring in 2 days.
	uid := int64(42)
	h.subs[9201] = billing_models.SubscriptionRecord{
		ID: 9201, UserID: &uid, Provider: billing_models.ProviderGoCardless,
		PlanCode: PlanCodePlusPass30D, Tier: billing_models.TierPlus, Mode: billing_models.ModeOneOff,
		Status: billing_models.SubStatusActive, Currency: billing_models.CurrencyEUR,
		NetAmountMinor: 599, GrossAmountMinor: 599, TaxCountryCode: "FR",
		CurrentPeriodStartMs: h.now.AddDate(0, 0, -28).UnixMilli(),
		CurrentPeriodEndMs:   h.now.Add(48 * time.Hour).UnixMilli(),
	}
	sent, errRem := h.svc.SendExpiryReminders(ctx)
	require.NoError(t, errRem)
	assert.Equal(t, 1, sent)
	sent2, errRem2 := h.svc.SendExpiryReminders(ctx)
	require.NoError(t, errRem2)
	assert.Equal(t, 0, sent2, "expiry reminder must not repeat for the same period")

	// 2. Generic Products CRUD + public filtering.
	prod, errProd := h.svc.AdminUpsertProduct(ctx, 1, billing_models.AdminUpsertProductRequest{
		SKU: "pack_stickers_01", Kind: billing_models.ProductKindDigitalGood,
		Name: "Pack Stickers Numan", Description: "Pack numérique",
	})
	require.NoError(t, errProd)
	assert.Equal(t, "pack_stickers_01", prod.SKU)

	prodsResp, errListP := h.svc.ListProducts(ctx, billing_models.ListProductsRequest{}, true)
	require.NoError(t, errListP)
	require.Len(t, prodsResp.Products, 1)

	// 3. Payment history enriched with downloadable invoice & credit note.
	payID := int64(9202)
	h.payments[payID] = billing_models.PaymentRecord{
		ID: payID, UserID: &uid, Provider: billing_models.ProviderMollie,
		ExternalPaymentRef: "tr_hist_1", Status: billing_models.PayStatusRefunded,
		Currency: billing_models.CurrencyEUR, NetAmountMinor: 599, GrossAmountMinor: 599,
		TaxCountryCode: "FR", SettledAtMs: h.now.UnixMilli(), CreatedAtMs: h.now.UnixMilli(),
	}
	h.invoices[9203] = billing_models.InvoiceRecord{
		ID: 9203, InvoiceNumber: "FAC-2026-000920", UserID: &uid, PaymentID: payID,
		ArchiveStatus: billing_models.ArchiveStatusArchived, PDFStorageKey: "invoices/2026/FAC-2026-000920.pdf",
	}
	h.creditNotes[9204] = billing_models.CreditNoteRecord{
		ID: 9204, CreditNoteNumber: "AVO-2026-000920", UserID: &uid, PaymentID: &payID,
		GrossAmountMinor: -599, ArchiveStatus: billing_models.ArchiveStatusArchived,
		PDFStorageKey: "credit-notes/2026/AVO-2026-000920.pdf",
	}
	hist, errHist := h.svc.ListUserPayments(ctx, uid, billing_models.ListPaymentsRequest{Limit: 10})
	require.NoError(t, errHist)
	require.Len(t, hist.Payments, 1)
	assert.True(t, hist.Payments[0].InvoiceDownloadable)
	assert.Equal(t, "FAC-2026-000920", hist.Payments[0].InvoiceNumber)
	require.Len(t, hist.Payments[0].CreditNotes, 1)
	assert.True(t, hist.Payments[0].CreditNotes[0].Downloadable)
}
