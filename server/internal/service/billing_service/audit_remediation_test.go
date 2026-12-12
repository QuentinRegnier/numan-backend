package billing_service

import (
	"context"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/billing_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAuditRemediation_ReconciliationCanonicalBareStatusParity(t *testing.T) {
	ctx := context.Background()
	h := newBillingTestHarness(t)
	uid := int64(501)

	h.payments[5010] = billing_models.PaymentRecord{
		ID: 5010, UserID: &uid, Provider: billing_models.ProviderGoCardless, ExternalPaymentRef: "PM_RECON_5010",
		Status: billing_models.PayStatusPendingSettlement, Currency: billing_models.CurrencyEUR,
		NetAmountMinor: 833, VATAmountMinor: 167, GrossAmountMinor: 1000, VATRateBps: 2000,
		FXRateMicros: FXRateMicrosScale, EURNetAmountMinor: 833, TaxCountryCode: "FR",
		UpdatedAtMs: h.now.Add(-3 * time.Hour).UnixMilli(),
	}
	h.mandates[5011] = billing_models.MandateRecord{
		ID: 5011, UserID: &uid, Provider: billing_models.ProviderGoCardless, ExternalMandateRef: "MD_RECON_5011",
		Status: billing_models.MandateStatusPending, UpdatedAtMs: h.now.Add(-3 * time.Hour).UnixMilli(),
	}
	mid := int64(5011)
	h.subs[5012] = billing_models.SubscriptionRecord{
		ID: 5012, UserID: &uid, Provider: billing_models.ProviderGoCardless, PlanCode: "plus_monthly",
		Tier: billing_models.TierPlus, Mode: billing_models.ModeRecurring, Status: billing_models.SubStatusPendingMandate,
		MandateID: &mid, Currency: billing_models.CurrencyEUR, NetAmountMinor: 833, VATAmountMinor: 167,
		GrossAmountMinor: 1000, VATRateBps: 2000, TaxCountryCode: "FR", Version: 1,
	}

	// Gateway returns canonical bare statuses ("settled" / "active"), matching serverless/payment adapters.
	h.gw.statusResponses["payment:PM_RECON_5010"] = billing_models.StatusResult{
		Version: billing_models.ContractVersionV1, Provider: billing_models.ProviderGoCardless,
		ResourceType: billing_models.ResourcePayment, ExternalRefID: "PM_RECON_5010",
		CanonicalStatus: billing_models.StatusPaymentSettled, AmountMinor: 1000, Currency: billing_models.CurrencyEUR,
		UpdatedAtMs: h.now.UnixMilli(),
	}
	h.gw.statusResponses["mandate:MD_RECON_5011"] = billing_models.StatusResult{
		Version: billing_models.ContractVersionV1, Provider: billing_models.ProviderGoCardless,
		ResourceType: billing_models.ResourceMandate, ExternalRefID: "MD_RECON_5011",
		CanonicalStatus: billing_models.StatusMandateActive, MandateRUM: "RUM-5011",
		UpdatedAtMs: h.now.UnixMilli(),
	}

	payN, err := h.svc.ReconcilePendingSettlements(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, payN)
	assert.Equal(t, billing_models.PayStatusSettled, h.payments[5010].Status)
	assert.Len(t, h.invoices, 1, "reconciled settlement must issue immutable invoice")

	mdN, err := h.svc.ReconcilePendingMandates(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, mdN)
	assert.Equal(t, billing_models.MandateStatusActive, h.mandates[5011].Status)
	// Mandate activation alone MUST NOT activate unpaid subscription entitlement before payment.settled.
	assert.Equal(t, billing_models.SubStatusPendingMandate, h.subs[5012].Status)
}

func TestAuditRemediation_MultiProviderCorrelationAndMonth2Renewals(t *testing.T) {
	ctx := context.Background()

	t.Run("gocardless_billing_request_to_mandate_payment_settlement", func(t *testing.T) {
		h := newBillingTestHarness(t)
		uid := int64(601)
		h.checkouts[6010] = billing_models.CheckoutRecord{
			ID: 6010, UserID: &uid, IdempotencyKey: "idem-gc-6010", Provider: billing_models.ProviderGoCardless,
			Mode: billing_models.ModeRecurring, PlanCode: "plus_monthly", Status: "pending",
			Currency: billing_models.CurrencyEUR, NetAmountMinor: 833, VATAmountMinor: 167, GrossAmountMinor: 1000,
			VATRateBps: 2000, TaxCountryCode: "FR", FXRateMicros: FXRateMicrosScale,
			ExternalSessionID: "BRF6010", ExternalRefID: "BRQ6010",
		}

		// 1. billing_requests.fulfilled -> mandate.active with CheckoutRefID=BRQ6010
		ack1, err := h.svc.ProcessCanonicalWebhook(ctx, billing_models.CanonicalWebhookEvent{
			Version: billing_models.ContractVersionV1, EventID: "EV_GC_1", Provider: billing_models.ProviderGoCardless,
			ExternalRefID: "MD6010", CheckoutRefID: "BRQ6010", MandateRefID: "MD6010",
			EventType: billing_models.EventMandateActive, OccurredAtMs: h.now.UnixMilli(),
		})
		require.NoError(t, err)
		assert.Equal(t, "processed", ack1.Status)

		// 2. billing_requests.fulfilled -> payment.pending with CheckoutRefID=BRQ6010, MandateRefID=MD6010
		ack2, err := h.svc.ProcessCanonicalWebhook(ctx, billing_models.CanonicalWebhookEvent{
			Version: billing_models.ContractVersionV1, EventID: "EV_GC_1:payment", Provider: billing_models.ProviderGoCardless,
			ExternalRefID: "PM6010", CheckoutRefID: "BRQ6010", MandateRefID: "MD6010",
			EventType: billing_models.EventPaymentPending, AmountMinor: 1000, Currency: billing_models.CurrencyEUR,
			OccurredAtMs: h.now.UnixMilli(),
		})
		require.NoError(t, err)
		assert.Equal(t, "processed", ack2.Status)

		// 3. payments.confirmed -> PM6010 correlates to checkout + subscription and issues invoice!
		ack3, err := h.svc.ProcessCanonicalWebhook(ctx, billing_models.CanonicalWebhookEvent{
			Version: billing_models.ContractVersionV1, EventID: "EV_GC_2", Provider: billing_models.ProviderGoCardless,
			ExternalRefID: "PM6010", EventType: billing_models.EventPaymentSettled,
			AmountMinor: 1000, Currency: billing_models.CurrencyEUR, OccurredAtMs: h.now.UnixMilli(),
		})
		require.NoError(t, err)
		assert.Equal(t, "processed", ack3.Status)
		assert.Len(t, h.invoices, 1)
		assert.Equal(t, billing_models.TierPlus, h.entitlements[uid].Tier)
	})

	t.Run("mollie_first_payment_links_mandate_and_month2_renewal_extends_subscription", func(t *testing.T) {
		h := newBillingTestHarness(t)
		uid := int64(602)
		h.checkouts[6020] = billing_models.CheckoutRecord{
			ID: 6020, UserID: &uid, IdempotencyKey: "idem-mollie-6020", Provider: billing_models.ProviderMollie,
			Mode: billing_models.ModeRecurring, PlanCode: "plus_monthly", Status: "pending",
			Currency: billing_models.CurrencyEUR, NetAmountMinor: 833, VATAmountMinor: 167, GrossAmountMinor: 1000,
			VATRateBps: 2000, TaxCountryCode: "FR", FXRateMicros: FXRateMicrosScale,
			ExternalSessionID: "tr_first_6020", ExternalRefID: "tr_first_6020",
		}

		// Month 1 payment settles with MandateRefID="cst_602:mdt_602".
		ack1, err := h.svc.ProcessCanonicalWebhook(ctx, billing_models.CanonicalWebhookEvent{
			Version: billing_models.ContractVersionV1, EventID: "mollie:tr_first_6020:payment.settled",
			Provider: billing_models.ProviderMollie, ExternalRefID: "tr_first_6020", MandateRefID: "cst_602:mdt_602",
			EventType: billing_models.EventPaymentSettled, AmountMinor: 1000, Currency: billing_models.CurrencyEUR,
			OccurredAtMs: h.now.UnixMilli(),
		})
		require.NoError(t, err)
		assert.Equal(t, "processed", ack1.Status)
		require.Len(t, h.subs, 1)
		var firstPeriodEnd int64
		for _, sub := range h.subs {
			require.NotNil(t, sub.MandateID, "Mollie customerId:mandateId must be linked on first settlement")
			firstPeriodEnd = sub.CurrentPeriodEndMs
		}

		// Month 2 renewal arrives with new payment ID tr_ren_6020 and MandateRefID="cst_602:mdt_602".
		h.now = h.now.Add(29 * 24 * time.Hour)
		ack2, err := h.svc.ProcessCanonicalWebhook(ctx, billing_models.CanonicalWebhookEvent{
			Version: billing_models.ContractVersionV1, EventID: "mollie:tr_ren_6020:payment.settled",
			Provider: billing_models.ProviderMollie, ExternalRefID: "tr_ren_6020", MandateRefID: "cst_602:mdt_602",
			EventType: billing_models.EventPaymentSettled, AmountMinor: 1000, Currency: billing_models.CurrencyEUR,
			OccurredAtMs: h.now.UnixMilli(),
		})
		require.NoError(t, err)
		assert.Equal(t, "processed", ack2.Status)
		assert.Len(t, h.payments, 2)
		assert.Len(t, h.invoices, 2)
		for _, sub := range h.subs {
			assert.Greater(t, sub.CurrentPeriodEndMs, firstPeriodEnd, "Month-2 renewal must extend current_period_end_ms")
		}
	})

	t.Run("novalnet_renewal_correlates_via_parent_ref_and_uses_authoritative_gbp_fx", func(t *testing.T) {
		h := newBillingTestHarness(t)
		uid := int64(603)
		h.checkouts[6030] = billing_models.CheckoutRecord{
			ID: 6030, UserID: &uid, IdempotencyKey: "idem-nn-6030", Provider: billing_models.ProviderNovalnet,
			Mode: billing_models.ModeRecurring, PlanCode: "plus_monthly", Status: "pending",
			Currency: billing_models.CurrencyGBP, NetAmountMinor: 833, VATAmountMinor: 167, GrossAmountMinor: 1000,
			VATRateBps: 2000, TaxCountryCode: "GB", FXRateMicros: 1_150_000,
			ExternalSessionID: "17000001", ExternalRefID: "17000001",
		}

		// Month 1 payment settles.
		_, err := h.svc.ProcessCanonicalWebhook(ctx, billing_models.CanonicalWebhookEvent{
			Version: billing_models.ContractVersionV1, EventID: "novalnet:17000001:payment",
			Provider: billing_models.ProviderNovalnet, ExternalRefID: "17000001",
			EventType: billing_models.EventPaymentSettled, AmountMinor: 1000, Currency: billing_models.CurrencyGBP,
			OccurredAtMs: h.now.UnixMilli(),
		})
		require.NoError(t, err)
		require.Len(t, h.invoices, 1)

		// Month 2 RENEWAL arrives with NEW TID 17000002 and ParentRefID=17000001.
		h.now = h.now.Add(29 * 24 * time.Hour)
		ack2, err := h.svc.ProcessCanonicalWebhook(ctx, billing_models.CanonicalWebhookEvent{
			Version: billing_models.ContractVersionV1, EventID: "novalnet:17000002:renewal",
			Provider: billing_models.ProviderNovalnet, ExternalRefID: "17000002", ParentRefID: "17000001",
			EventType: billing_models.EventPaymentSettled, AmountMinor: 1000, Currency: billing_models.CurrencyGBP,
			OccurredAtMs: h.now.UnixMilli(),
		})
		require.NoError(t, err)
		assert.Equal(t, "processed", ack2.Status)
		assert.Len(t, h.payments, 2, "renewal must create distinct Payment #2 instead of TransitionNoOp")
		assert.Len(t, h.invoices, 2, "renewal must issue Invoice #2")

		var renewalPay billing_models.PaymentRecord
		for _, p := range h.payments {
			if p.ExternalPaymentRef == "17000002" {
				renewalPay = p
			}
		}
		assert.Equal(t, int64(1_150_000), renewalPay.FXRateMicros, "GBP renewal MUST use authoritative FX rate, never 1:1")
		assert.NotEqual(t, renewalPay.NetAmountMinor, renewalPay.EURNetAmountMinor)
	})
}

func TestAuditRemediation_PartialRefundLifecycleCreditNotesAndAmbiguousReconciliation(t *testing.T) {
	ctx := context.Background()
	h := newBillingTestHarness(t)
	uid := int64(701)
	adminID := int64(9001)

	// Seed a settled 10.00 EUR payment + its immutable FAC invoice (Net 8.33, VAT 1.67, Gross 10.00).
	h.payments[7010] = billing_models.PaymentRecord{
		ID: 7010, UserID: &uid, Provider: billing_models.ProviderGoCardless, ExternalPaymentRef: "PM_7010",
		Status: billing_models.PayStatusSettled, Currency: billing_models.CurrencyEUR,
		NetAmountMinor: 833, VATAmountMinor: 167, GrossAmountMinor: 1000, VATRateBps: 2000,
		FXRateMicros: FXRateMicrosScale, EURNetAmountMinor: 833, TaxCountryCode: "FR",
	}
	h.invoices[7011] = billing_models.InvoiceRecord{
		ID: 7011, InvoiceNumber: "FAC-2026-000701", FiscalYear: 2026, UserID: &uid, PaymentID: 7010,
		Provider: billing_models.ProviderGoCardless, ExternalRefID: "PM_7010", Currency: billing_models.CurrencyEUR,
		NetAmountMinor: 833, VATAmountMinor: 167, GrossAmountMinor: 1000, VATRateBps: 2000,
		FXRateMicros: FXRateMicrosScale, EURNetAmountMinor: 833, CustomerCountryCode: "FR",
	}

	// 1. Missing manual admin authorization (authorizedByUserID == 0) fails closed with 403.
	_, errNoAdmin := h.svc.AdminRefundPayment(ctx, 0, billing_models.AdminRefundRequest{
		PaymentID: 7010, AmountMinor: 400, IdempotencyKey: "idem-no-admin", Reason: "unauth",
	})
	require.Error(t, errNoAdmin)
	appErr, ok := numan_error.AsAppError(errNoAdmin)
	require.True(t, ok)
	assert.Equal(t, http.StatusForbidden, appErr.HTTPStatus)

	// 2. First partial refund of 4.00 EUR succeeds and records AuthorizedByUserID.
	r1, err := h.svc.AdminRefundPayment(ctx, adminID, billing_models.AdminRefundRequest{
		PaymentID: 7010, AmountMinor: 400, IdempotencyKey: "idem-part-400", Reason: "partial_1",
	})
	require.NoError(t, err)
	assert.NotEmpty(t, r1.ExternalRefundRef)

	// Verify authorized_by_user_id persisted on refund row.
	var refRow1 billing_models.RefundRecord
	for _, r := range h.refunds {
		if r.IdempotencyKey == "idem-part-400" {
			refRow1 = r
		}
	}
	assert.Equal(t, adminID, refRow1.AuthorizedByUserID)
	assert.False(t, refRow1.RequestedFull)
	assert.NotEmpty(t, refRow1.RequestHash)

	// 3. Replaying idem-part-400 with AmountMinor == 0 (full) MUST fail with 409 Conflict (closes bypass!).
	_, errZeroReplay := h.svc.AdminRefundPayment(ctx, adminID, billing_models.AdminRefundRequest{
		PaymentID: 7010, AmountMinor: 0, IdempotencyKey: "idem-part-400", Reason: "partial_1",
	})
	require.Error(t, errZeroReplay)
	appZero, ok := numan_error.AsAppError(errZeroReplay)
	require.True(t, ok)
	assert.Equal(t, http.StatusConflict, appZero.HTTPStatus)

	// 4. First partial refund webhook arrives -> payment transitions to partially_refunded (NOT refunded)
	//    and issues proportional partial credit note #1 (-400 gross, -333 net, -67 VAT).
	ack1, err := h.svc.ProcessCanonicalWebhook(ctx, billing_models.CanonicalWebhookEvent{
		Version: billing_models.ContractVersionV1, EventID: "EV_REF_1", Provider: billing_models.ProviderGoCardless,
		ExternalRefID: "PM_7010", ExternalRefundRef: r1.ExternalRefundRef,
		EventType: billing_models.EventPaymentRefunded, AmountMinor: 400, Currency: billing_models.CurrencyEUR,
		FailureReason: "partial_1", OccurredAtMs: h.now.UnixMilli(),
	})
	require.NoError(t, err)
	assert.Equal(t, "processed", ack1.Status)
	assert.Equal(t, billing_models.PayStatusPartiallyRefunded, h.payments[7010].Status)
	require.Len(t, h.creditNotes, 1)
	for _, cn := range h.creditNotes {
		assert.Equal(t, int64(-400), cn.GrossAmountMinor)
		assert.Equal(t, int64(-333), cn.NetAmountMinor)
		assert.Equal(t, int64(-67), cn.VATAmountMinor)
	}

	// 5. Second partial refund of remaining 6.00 EUR succeeds while payment is partially_refunded!
	r2, err := h.svc.AdminRefundPayment(ctx, adminID, billing_models.AdminRefundRequest{
		PaymentID: 7010, AmountMinor: 600, IdempotencyKey: "idem-part-600", Reason: "partial_2",
	})
	require.NoError(t, err)

	// Second refund webhook transitions payment to refunded and issues proportional credit note #2 (-600 gross).
	ack2, err := h.svc.ProcessCanonicalWebhook(ctx, billing_models.CanonicalWebhookEvent{
		Version: billing_models.ContractVersionV1, EventID: "EV_REF_2", Provider: billing_models.ProviderGoCardless,
		ExternalRefID: "PM_7010", ExternalRefundRef: r2.ExternalRefundRef,
		EventType: billing_models.EventPaymentRefunded, AmountMinor: 600, Currency: billing_models.CurrencyEUR,
		FailureReason: "partial_2", OccurredAtMs: h.now.UnixMilli(),
	})
	require.NoError(t, err)
	assert.Equal(t, "processed", ack2.Status)
	assert.Equal(t, billing_models.PayStatusRefunded, h.payments[7010].Status)
	assert.Len(t, h.creditNotes, 2)
	var totalCredited int64
	for _, cn := range h.creditNotes {
		totalCredited += -cn.GrossAmountMinor
	}
	assert.Equal(t, int64(1000), totalCredited, "cumulative partial credit notes must equal original invoice gross")

	// 6. Ambiguous refund outcome + ReconcilePendingRefunds resolution without re-issuing PSP refund.
	h.payments[7020] = billing_models.PaymentRecord{
		ID: 7020, UserID: &uid, Provider: billing_models.ProviderGoCardless, ExternalPaymentRef: "PM_7020",
		Status: billing_models.PayStatusSettled, Currency: billing_models.CurrencyEUR,
		NetAmountMinor: 500, GrossAmountMinor: 500, FXRateMicros: FXRateMicrosScale, EURNetAmountMinor: 500, TaxCountryCode: "FR",
	}
	h.gw.mu.Lock()
	h.gw.refundErr = numan_error.NewAppError(http.StatusGatewayTimeout, numan_error.CodeBillingPaymentGatewayError, "gateway timeout", nil)
	h.gw.mu.Unlock()

	_, errAmb := h.svc.AdminRefundPayment(ctx, adminID, billing_models.AdminRefundRequest{
		PaymentID: 7020, AmountMinor: 500, IdempotencyKey: "idem-amb-7020", Reason: "timeout_test",
	})
	require.Error(t, errAmb)
	appAmb, ok := numan_error.AsAppError(errAmb)
	require.True(t, ok)
	assert.Equal(t, numan_error.CodeBillingRefundAmbiguous, appAmb.Code)

	// Replaying the ambiguous key returns CodeBillingRefundAmbiguous WITHOUT re-calling PSP.
	callsBefore := len(h.gw.refundCmds)
	_, errAmbReplay := h.svc.AdminRefundPayment(ctx, adminID, billing_models.AdminRefundRequest{
		PaymentID: 7020, AmountMinor: 500, IdempotencyKey: "idem-amb-7020", Reason: "timeout_test",
	})
	require.Error(t, errAmbReplay)
	assert.Equal(t, callsBefore, len(h.gw.refundCmds), "ambiguous key replay must never re-invoke PSP")

	// ReconcilePendingRefunds resolves ambiguous refund safely when PSP reports payment refunded.
	h.now = h.now.Add(10 * time.Minute)
	h.gw.statusResponses["payment:PM_7020"] = billing_models.StatusResult{
		Version: billing_models.ContractVersionV1, Provider: billing_models.ProviderGoCardless,
		ResourceType: billing_models.ResourcePayment, ExternalRefID: "PM_7020",
		CanonicalStatus: billing_models.StatusPaymentRefunded, AmountMinor: 500, Currency: billing_models.CurrencyEUR,
		UpdatedAtMs: h.now.UnixMilli(),
	}
	reconciled, errRec := h.svc.ReconcilePendingRefunds(ctx)
	require.NoError(t, errRec)
	assert.Equal(t, 1, reconciled)
	assert.Equal(t, billing_models.PayStatusRefunded, h.payments[7020].Status)
}

func TestAuditRemediation_CreateCheckoutReserveBeforePSPClosesDuplicateRace(t *testing.T) {
	ctx := context.Background()
	h := newBillingTestHarness(t)

	start := make(chan struct{})
	var wg sync.WaitGroup
	var okCount, errCount atomic.Int32
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, err := h.svc.CreateCheckout(ctx, 888, "FR", "iphash", "uahash", "alice@numan.test", billing_models.CreateCheckoutRequest{
				IdempotencyKey:  "idem-race-888",
				PlanCode:        "plus_monthly",
				Currency:        billing_models.CurrencyEUR,
				SuccessURL:      "https://numan.app/billing/success",
				CancelURL:       "https://numan.app/billing/cancel",
				BankCountryCode: "FR",
				Consent: billing_models.ConsentInput{
					TermsVersion:             "2026-12",
					TermsAccepted:            true,
					AutoRenewalAccepted:      true,
					WithdrawalWaiverAccepted: true,
					WaiverTextHash:           "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
				},
			})
			if err == nil {
				okCount.Add(1)
			} else {
				errCount.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()

	// Exactly ONE PSP CreateCheckout call must ever be fired across all 4 racing requests!
	assert.Equal(t, 1, h.gw.checkoutCalls, "reserve-before-call must guarantee at most 1 PSP checkout session")
	assert.GreaterOrEqual(t, okCount.Load(), int32(1))
}

func TestAuditRemediation_ExportServiceMixedCurrencyBreakdownAndNegativeTurnoverClamp(t *testing.T) {
	ctx := context.Background()

	// 1. Mixed-currency export (EUR + GBP + CHF) never mixes raw pence/cents/rappen into one scalar.
	expSvc := NewExportService(ExportServiceDeps{
		NowFn: func() time.Time { return time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC) },
		ListAccountingExport: func(_ context.Context, _, _ int64, _ bool) ([]billing_models.AccountingExportRow, error) {
			return []billing_models.AccountingExportRow{
				{
					DocumentType: "invoice", DocumentNumber: "FAC-2026-000001", Currency: billing_models.CurrencyEUR,
					NetAmountMinor: 833, VATAmountMinor: 167, GrossAmountMinor: 1000, FXRateMicros: 1_000_000, EURNetAmountMinor: 833,
				},
				{
					DocumentType: "invoice", DocumentNumber: "FAC-2026-000002", Currency: billing_models.CurrencyGBP,
					NetAmountMinor: 833, VATAmountMinor: 167, GrossAmountMinor: 1000, FXRateMicros: 1_200_000, EURNetAmountMinor: 1000,
				},
			}, nil
		},
	})

	resp, err := expSvc.GenerateQuarterlyEReportingExport(ctx, billing_models.AdminExportRequest{Year: 2026, Quarter: 2, Format: "json"})
	require.NoError(t, err)
	assert.Equal(t, int64(1833), resp.TotalEURNetMinor)
	assert.Equal(t, int64(167+200), resp.TotalVATMinor, "TotalVATMinor must be EUR-normalized (167 EUR + round(167*1.2)=200 EUR)")
	assert.Equal(t, int64(1000+1200), resp.TotalGrossMinor, "TotalGrossMinor must be EUR-normalized (1000 EUR + 1200 EUR)")
	require.Contains(t, resp.TotalsByCurrency, billing_models.CurrencyEUR)
	require.Contains(t, resp.TotalsByCurrency, billing_models.CurrencyGBP)
	assert.Equal(t, int64(1000), resp.TotalsByCurrency[billing_models.CurrencyGBP].GrossAmountMinor)

	// 2. Negative rolling turnover (credit notes exceeding Q1 invoices) is clamped to 0 in Go (never HTTP 400).
	h := newBillingTestHarness(t)
	h.svc.deps.GetRollingEUCrossBorderNet = func(_ context.Context, _ int) (int64, int64, error) {
		return -5000, -1000, nil
	}
	quote, errQuote := h.svc.GetQuote(ctx, 42, "DE", billing_models.QuoteRequest{
		PlanCode: "plus_monthly", Currency: billing_models.CurrencyEUR, BankCountryCode: "DE",
	})
	require.NoError(t, errQuote)
	assert.Equal(t, "DE", quote.TaxCountryCode)
}
