package billing_service

import (
	"context"
	"math"
	"net/http"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/billing_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBillingService_Resilience_CacheWSNotificationEmailAndDBFailures(t *testing.T) {
	ctx := context.Background()
	h := newBillingTestHarness(t)
	uid := int64(42)

	// 1. Inject failures across Redis cache publish, WebSocket broadcast, notification dispatch, and SMTP email.
	//    Financial ACID commit MUST still succeed and return "processed" without panicking.
	h.svc.deps.PublishEntitlementUpdate = func(_ context.Context, _ billing_models.EntitlementView) (int64, error) {
		return 0, numan_error.NewAppError(http.StatusServiceUnavailable, numan_error.CodeServiceUnavailable, "redis unreachable", nil)
	}
	h.svc.deps.PublishRealtimeEvent = func(_ context.Context, _ string, _ any, _ []int64) error {
		return numan_error.NewAppError(http.StatusServiceUnavailable, numan_error.CodeServiceUnavailable, "ws hub down", nil)
	}
	h.svc.deps.SendNotification = func(_ context.Context, _, _ int64, _ string, _ int64) error {
		return numan_error.NewAppError(http.StatusServiceUnavailable, numan_error.CodeServiceUnavailable, "push service down", nil)
	}
	h.svc.deps.SendEmail = func(_ context.Context, _, _, _ string, _ map[string]any) error {
		return numan_error.NewAppError(http.StatusBadGateway, numan_error.CodeServiceUnavailable, "smtp down", nil)
	}

	h.checkouts[5001] = billing_models.CheckoutRecord{
		ID: 5001, UserID: &uid, IdempotencyKey: "idem-resilience-1", Provider: billing_models.ProviderGoCardless,
		Mode: billing_models.ModeRecurring, PlanCode: PlanCodePlusMonthly, Status: "pending",
		Currency: billing_models.CurrencyEUR, NetAmountMinor: 499, GrossAmountMinor: 499,
		FXRateMicros: FXRateMicrosScale, TaxCountryCode: "FR", ExternalRefID: "PM-RESILIENT-1",
	}

	ack, err := h.svc.ProcessCanonicalWebhook(ctx, billing_models.CanonicalWebhookEvent{
		Version: billing_models.ContractVersionV1, EventID: "evt-resilient-settle",
		Provider: billing_models.ProviderGoCardless, ExternalRefID: "PM-RESILIENT-1",
		EventType: billing_models.EventPaymentSettled, AmountMinor: 499, Currency: billing_models.CurrencyEUR,
		OccurredAtMs: h.now.UnixMilli(),
	})
	require.NoError(t, err)
	assert.Equal(t, "processed", ack.Status)
	assert.Len(t, h.invoices, 1, "immutable invoice must commit even when Redis/WS/SMTP/Push fail")

	// 2. Simulated PostgreSQL transaction failure rolls back cleanly without persisting partial state.
	h.failNextTx = numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "simulated db outage", nil)
	_, errDB := h.svc.ProcessCanonicalWebhook(ctx, billing_models.CanonicalWebhookEvent{
		Version: billing_models.ContractVersionV1, EventID: "evt-db-down",
		Provider: billing_models.ProviderGoCardless, ExternalRefID: "PM-RESILIENT-1",
		EventType: billing_models.EventPaymentRefunded, AmountMinor: 499, Currency: billing_models.CurrencyEUR,
		OccurredAtMs: h.now.UnixMilli(),
	})
	require.Error(t, errDB)
	assert.Empty(t, h.creditNotes, "rolled-back tx must not persist credit notes")
	_, claimed := h.webhooks["gocardless:evt-db-down"]
	assert.False(t, claimed, "rolled-back tx must not leave webhook claimed")
}

func TestBillingService_Security_ValidationRedirectsIDORAndOverflow(t *testing.T) {
	ctx := context.Background()
	h := newBillingTestHarness(t)
	ownerID := int64(42)
	attackerID := int64(99)

	// 1. Open-redirect / SSRF / injection attempts on checkout SuccessURL & CancelURL.
	maliciousRedirects := []string{
		"http://numan.app/billing/success",
		"https://numan.app.evil.com/phish",
		"https://evil.com/@numan.app/steal",
		"javascript:alert(1)",
		"https://169.254.169.254/latest/meta-data",
	}
	for _, badURL := range maliciousRedirects {
		err := ValidateRedirectURL(badURL, []string{"numan.app", "www.numan.app"})
		assert.Error(t, err, "redirect URL %q must be rejected", badURL)
	}
	assert.NoError(t, ValidateRedirectURL("https://numan.app/billing/success?ok=1", []string{"numan.app"}))

	// 2. Negative amounts, overflow arithmetic, and unsupported currencies rejected cleanly.
	_, _, errNeg := SplitGrossToNetAndVAT(-100, 2000)
	require.Error(t, errNeg)
	_, errOvfAdd := SafeAddInt64(math.MaxInt64, 1)
	require.Error(t, errOvfAdd)
	_, errOvfMul := SafeMulDivHalfUp(math.MaxInt64, 2000, 1)
	require.Error(t, errOvfMul)

	_, errBadCurrency := h.svc.GetQuote(ctx, ownerID, "FR", billing_models.QuoteRequest{
		PlanCode: PlanCodePlusMonthly, Currency: "USD",
	})
	require.Error(t, errBadCurrency)

	_, errSQLiPlan := h.svc.GetQuote(ctx, ownerID, "FR", billing_models.QuoteRequest{
		PlanCode: "plus_monthly' OR '1'='1", Currency: billing_models.CurrencyEUR,
	})
	require.Error(t, errSQLiPlan)

	// 3. Cross-user IDOR on CancelSubscription rejected with 403 Forbidden.
	h.subs[808] = billing_models.SubscriptionRecord{
		ID: 808, UserID: &ownerID, Provider: billing_models.ProviderGoCardless, PlanCode: PlanCodePlusMonthly,
		Tier: billing_models.TierPlus, Mode: billing_models.ModeRecurring, Status: billing_models.SubStatusActive,
		Currency: billing_models.CurrencyEUR, GrossAmountMinor: 499, TaxCountryCode: "FR",
		CurrentPeriodEndMs: h.now.Add(15 * 24 * time.Hour).UnixMilli(), Version: 1,
	}
	_, errIDOR := h.svc.CancelSubscription(ctx, attackerID, "bob@numan.test", billing_models.CancelSubscriptionRequest{
		SubscriptionID: 808, Immediate: true, Reason: "unauthorized_attempt",
	})
	require.Error(t, errIDOR)
	appErr, ok := numan_error.AsAppError(errIDOR)
	require.True(t, ok)
	assert.Equal(t, http.StatusForbidden, appErr.HTTPStatus)
	assert.Equal(t, billing_models.SubStatusActive, h.subs[808].Status, "attacker must not alter victim subscription")

	// 4. Negative refund amount rejected at validation layer before touching DB or PSP.
	_, errNegRef := h.svc.AdminRefundPayment(ctx, 1, billing_models.AdminRefundRequest{
		PaymentID: 1, AmountMinor: -50, IdempotencyKey: "neg-ref", Reason: "invalid",
	})
	require.Error(t, errNegRef)
}
