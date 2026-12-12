package billing_service

import (
	"context"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/billing_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestReviewRemediation_MandateActiveDoesNotDoublePeriodOrGrantUnpaidAccess(t *testing.T) {
	ctx := context.Background()
	h := newBillingTestHarness(t)

	uid := int64(701)
	h.checkouts[7010] = billing_models.CheckoutRecord{
		ID: 7010, UserID: &uid, IdempotencyKey: "idem-no-double-period", Provider: billing_models.ProviderGoCardless,
		Mode: billing_models.ModeRecurring, PlanCode: PlanCodePlusMonthly, Status: "pending",
		Currency: billing_models.CurrencyEUR, NetAmountMinor: 999, VATAmountMinor: 0, GrossAmountMinor: 999,
		VATRateBps: 0, TaxCountryCode: "FR", FXRateMicros: FXRateMicrosScale,
		ExternalSessionID: "BRF7010", ExternalRefID: "BRQ7010",
	}

	// 1. mandate.active arrives BEFORE payment.settled: subscription MUST stay pending_mandate (no free access).
	_, err := h.svc.ProcessCanonicalWebhook(ctx, billing_models.CanonicalWebhookEvent{
		Version: billing_models.ContractVersionV1, EventID: "EV_DP_1", Provider: billing_models.ProviderGoCardless,
		ExternalRefID: "MD7010", CheckoutRefID: "BRQ7010", MandateRefID: "MD7010",
		EventType: billing_models.EventMandateActive, OccurredAtMs: h.now.UnixMilli(),
	})
	require.NoError(t, err)
	require.Len(t, h.subs, 1)
	var sub billing_models.SubscriptionRecord
	for _, s := range h.subs {
		sub = s
	}
	assert.Equal(t, billing_models.SubStatusPendingMandate, sub.Status)
	assert.Zero(t, sub.CurrentPeriodEndMs, "pending_mandate must not pre-allocate a paid period")

	// 2. payment.settled arrives: subscription transitions to active with EXACTLY ONE monthly period (not 2 months).
	_, err = h.svc.ProcessCanonicalWebhook(ctx, billing_models.CanonicalWebhookEvent{
		Version: billing_models.ContractVersionV1, EventID: "EV_DP_2", Provider: billing_models.ProviderGoCardless,
		ExternalRefID: "PM7010", CheckoutRefID: "BRQ7010", MandateRefID: "MD7010",
		EventType: billing_models.EventPaymentSettled, AmountMinor: 999, Currency: billing_models.CurrencyEUR,
		BankCountryCode: "FR", OccurredAtMs: h.now.UnixMilli(),
	})
	require.NoError(t, err)
	for _, s := range h.subs {
		sub = s
	}
	assert.Equal(t, billing_models.SubStatusActive, sub.Status)
	expectedEnd := h.now.AddDate(0, 1, 0).UnixMilli()
	assert.Equal(t, expectedEnd, sub.CurrentPeriodEndMs, "initial settlement must grant exactly 1 period, not 2")
}

func TestReviewRemediation_PeriodEndCancelSurvivesMandateCancelled(t *testing.T) {
	ctx := context.Background()
	h := newBillingTestHarness(t)

	uid := int64(702)
	mid := int64(7020)
	h.mandates[mid] = billing_models.MandateRecord{
		ID: mid, UserID: &uid, Provider: billing_models.ProviderGoCardless,
		ExternalMandateRef: "MD7020", Status: billing_models.MandateStatusActive,
	}
	periodEnd := h.now.AddDate(0, 1, 0).UnixMilli()
	h.subs[7021] = billing_models.SubscriptionRecord{
		ID: 7021, UserID: &uid, Provider: billing_models.ProviderGoCardless,
		PlanCode: PlanCodePlusMonthly, Tier: billing_models.TierPlus, Mode: billing_models.ModeRecurring,
		Status: billing_models.SubStatusActive, MandateID: &mid,
		Currency: billing_models.CurrencyEUR, NetAmountMinor: 999, GrossAmountMinor: 999,
		TaxCountryCode: "FR", CurrentPeriodStartMs: h.now.UnixMilli(), CurrentPeriodEndMs: periodEnd, Version: 1,
	}

	// 1. User requests period-end cancellation (Immediate: false).
	res, err := h.svc.CancelSubscription(ctx, uid, "bob@numan.test", billing_models.CancelSubscriptionRequest{
		SubscriptionID: 7021, Immediate: false, Reason: "user_request",
	})
	require.NoError(t, err)
	assert.Equal(t, billing_models.SubStatusCancelledAtPeriodEnd, res.Status)

	// 2. PSP subsequently fires mandate.cancelled webhook: paid access until period end MUST be preserved!
	_, err = h.svc.ProcessCanonicalWebhook(ctx, billing_models.CanonicalWebhookEvent{
		Version: billing_models.ContractVersionV1, EventID: "EV_CANCEL_702", Provider: billing_models.ProviderGoCardless,
		ExternalRefID: "MD7020", MandateRefID: "MD7020",
		EventType: billing_models.EventMandateCancelled, OccurredAtMs: h.now.UnixMilli(),
	})
	require.NoError(t, err)
	assert.Equal(t, billing_models.SubStatusCancelledAtPeriodEnd, h.subs[7021].Status)
}

func TestReviewRemediation_RecurringOSSRenewalAndCHLegalMention(t *testing.T) {
	ctx := context.Background()
	h := newBillingTestHarness(t)

	// 1. Recurring EU OSS renewal must propagate OSSApplied=true and OSS legal mention onto renewal invoice.
	uid := int64(703)
	mid := int64(7030)
	h.mandates[mid] = billing_models.MandateRecord{
		ID: mid, UserID: &uid, Provider: billing_models.ProviderGoCardless,
		ExternalMandateRef: "MD7030", Status: billing_models.MandateStatusActive,
	}
	h.subs[7031] = billing_models.SubscriptionRecord{
		ID: 7031, UserID: &uid, Provider: billing_models.ProviderGoCardless,
		PlanCode: PlanCodePlusMonthly, Tier: billing_models.TierPlus, Mode: billing_models.ModeRecurring,
		Status: billing_models.SubStatusActive, MandateID: &mid,
		Currency: billing_models.CurrencyEUR, NetAmountMinor: 840, VATAmountMinor: 159, GrossAmountMinor: 999,
		VATRateBps: 1900, TaxCountryCode: "DE", OSSApplied: true,
		CurrentPeriodStartMs: h.now.AddDate(0, -1, 0).UnixMilli(),
		CurrentPeriodEndMs:   h.now.UnixMilli(), Version: 1,
	}

	_, err := h.svc.ProcessCanonicalWebhook(ctx, billing_models.CanonicalWebhookEvent{
		Version: billing_models.ContractVersionV1, EventID: "EV_OSS_RENEWAL_703", Provider: billing_models.ProviderGoCardless,
		ExternalRefID: "PM7030_M2", MandateRefID: "MD7030",
		EventType: billing_models.EventPaymentSettled, AmountMinor: 999, Currency: billing_models.CurrencyEUR,
		BankCountryCode: "DE", OccurredAtMs: h.now.UnixMilli(),
	})
	require.NoError(t, err)
	require.Len(t, h.invoices, 1)
	for _, inv := range h.invoices {
		assert.True(t, inv.OSSApplied, "recurring EU OSS renewal invoice must set OSSApplied=true")
		assert.Equal(t, LegalMentionEUOSS, inv.LegalMention)
	}

	// 2. Swiss (CH) 0% below-threshold legal mention must use CH export/non-registered mention (not FR franchise).
	assert.Equal(t, LegalMentionCHBelowThreshold, deriveLegalMentionForTax(false, false, "CH", 0))
	assert.Equal(t, LegalMentionEUOSS, deriveLegalMentionForTax(true, false, "DE", 1900))
	assert.Equal(t, LegalMentionFRFranchise, deriveLegalMentionForTax(false, true, "FR", 0))
}

func TestReviewRemediation_PartialRefundReplayNoDuplicateCreditNoteAndFullRefundRevokes(t *testing.T) {
	ctx := context.Background()
	h := newBillingTestHarness(t)

	uid := int64(704)
	subID := int64(7041)
	payID := int64(7042)
	h.subs[subID] = billing_models.SubscriptionRecord{
		ID: subID, UserID: &uid, Provider: billing_models.ProviderMollie,
		PlanCode: PlanCodePlusMonthly, Tier: billing_models.TierPlus, Mode: billing_models.ModeRecurring,
		Status: billing_models.SubStatusActive, Currency: billing_models.CurrencyEUR,
		NetAmountMinor: 999, GrossAmountMinor: 999, TaxCountryCode: "FR",
		CurrentPeriodStartMs: h.now.UnixMilli(), CurrentPeriodEndMs: h.now.AddDate(0, 1, 0).UnixMilli(), Version: 1,
	}
	h.payments[payID] = billing_models.PaymentRecord{
		ID: payID, SubscriptionID: &subID, UserID: &uid, Provider: billing_models.ProviderMollie,
		ExternalPaymentRef: "tr_704", Status: billing_models.PayStatusSettled,
		Currency: billing_models.CurrencyEUR, NetAmountMinor: 999, VATAmountMinor: 0, GrossAmountMinor: 999,
		VATRateBps: 0, FXRateMicros: FXRateMicrosScale, EURNetAmountMinor: 999, TaxCountryCode: "FR",
	}
	h.invoices[7043] = billing_models.InvoiceRecord{
		ID: 7043, InvoiceNumber: "FAC-2026-000704", UserID: &uid, PaymentID: payID,
		Currency: billing_models.CurrencyEUR, NetAmountMinor: 999, VATAmountMinor: 0, GrossAmountMinor: 999,
		VATRateBps: 0, FXRateMicros: FXRateMicrosScale, EURNetAmountMinor: 999,
		CustomerCountryCode: "FR", FranchiseApplied: true, LegalMention: LegalMentionFRFranchise,
		IssuedAtMs: h.now.UnixMilli(), RetentionUntilMs: variables.BillingStatutoryRetentionUntilMs(h.now),
	}

	// 1. First partial refund of 400 minor units -> emits 1 credit note for -400, subscription stays active.
	_, err := h.svc.ProcessCanonicalWebhook(ctx, billing_models.CanonicalWebhookEvent{
		Version: billing_models.ContractVersionV1, EventID: "EV_REF_704_1", Provider: billing_models.ProviderMollie,
		ExternalRefID: "tr_704", ExternalRefundRef: "re_704_1",
		EventType: billing_models.EventPaymentRefunded, AmountMinor: 400, Currency: billing_models.CurrencyEUR,
		OccurredAtMs: h.now.UnixMilli(),
	})
	require.NoError(t, err)
	assert.Len(t, h.creditNotes, 1)
	assert.Equal(t, billing_models.PayStatusPartiallyRefunded, h.payments[payID].Status)
	assert.Equal(t, billing_models.SubStatusActive, h.subs[subID].Status)

	// 2. Replayed partial refund with a DIFFERENT event_id but SAME external_refund_ref -> MUST NOT issue a 2nd credit note!
	_, err = h.svc.ProcessCanonicalWebhook(ctx, billing_models.CanonicalWebhookEvent{
		Version: billing_models.ContractVersionV1, EventID: "EV_REF_704_1_REPLAY", Provider: billing_models.ProviderMollie,
		ExternalRefID: "tr_704", ExternalRefundRef: "re_704_1",
		EventType: billing_models.EventPaymentRefunded, AmountMinor: 400, Currency: billing_models.CurrencyEUR,
		OccurredAtMs: h.now.UnixMilli(),
	})
	require.NoError(t, err)
	assert.Len(t, h.creditNotes, 1, "replayed partial refund must not create a duplicate immutable credit note")

	// 3. Remaining 599 minor units refunded -> full refund emits 2nd credit note AND revokes subscription to expired.
	_, err = h.svc.ProcessCanonicalWebhook(ctx, billing_models.CanonicalWebhookEvent{
		Version: billing_models.ContractVersionV1, EventID: "EV_REF_704_2", Provider: billing_models.ProviderMollie,
		ExternalRefID: "tr_704", ExternalRefundRef: "re_704_2",
		EventType: billing_models.EventPaymentRefunded, AmountMinor: 599, Currency: billing_models.CurrencyEUR,
		OccurredAtMs: h.now.UnixMilli(),
	})
	require.NoError(t, err)
	assert.Len(t, h.creditNotes, 2)
	assert.Equal(t, billing_models.PayStatusRefunded, h.payments[payID].Status)
	assert.Equal(t, billing_models.SubStatusExpired, h.subs[subID].Status, "full refund must revoke active subscription")
}

func TestReviewRemediation_GracePeriodDoesNotDoubleStack(t *testing.T) {
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	graceUntil := now.Add(-1 * time.Minute).UnixMilli() // Grace window already expired 1m ago
	view := billing_models.EntitlementView{
		UserID:       999,
		Tier:         billing_models.TierPlus,
		Status:       billing_models.SubStatusGracePeriod,
		ValidUntilMs: graceUntil,
	}
	// Even with a 24h dynamic BILLING_SUBSCRIPTION_GRACE_PERIOD, an expired grace_period MUST NOT double-stack!
	eff := billing_models.EvaluateEntitlementAt(view, 24*time.Hour, now.UnixMilli())
	assert.Equal(t, billing_models.TierFree, eff.Tier)
	assert.Equal(t, billing_models.SubStatusSuspended, eff.Status)
}
