package billing_service

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/billing_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNL6_PaywallDoubleGate_CheckoutAndWebhook(t *testing.T) {
	ctx := context.Background()

	validCheckoutReq := func(idemKey string) billing_models.CreateCheckoutRequest {
		return billing_models.CreateCheckoutRequest{
			PlanCode:       PlanCodePremiumMonthly,
			Currency:       billing_models.CurrencyEUR,
			IdempotencyKey: idemKey,
			SuccessURL:     "https://numan.app/billing/success",
			CancelURL:      "https://numan.app/billing/cancel",
			Consent:        validConsent(),
		}
	}

	t.Run("gate1_checkout_blocks_pending_failed_rejected_and_error_allows_approved", func(t *testing.T) {
		cases := []struct {
			name       string
			status     int
			lookupErr  error
			wantStatus int
			wantCode   string
		}{
			{"pending_returns_503", variables.SignupRiskStatusPending, nil, http.StatusServiceUnavailable, numan_error.CodeServiceUnavailable},
			{"failed_returns_503", variables.SignupRiskStatusFailed, nil, http.StatusServiceUnavailable, numan_error.CodeServiceUnavailable},
			{"missing_returns_503", variables.SignupRiskStatusMissing, nil, http.StatusServiceUnavailable, numan_error.CodeServiceUnavailable},
			{"backend_error_returns_503", variables.SignupRiskStatusApproved, errors.New("redis/pg down"), http.StatusServiceUnavailable, numan_error.CodeServiceUnavailable},
			{"rejected_returns_403", variables.SignupRiskStatusRejected, nil, http.StatusForbidden, numan_error.CodeUserBanned},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				h := newBillingTestHarness(t)
				h.svc.deps.GetSignupRiskStatus = func(_ context.Context, _ int64) (int, error) {
					return tc.status, tc.lookupErr
				}

				_, err := h.svc.CreateCheckout(ctx, 42, "FR", "iph", "uah", "alice@numan.test", validCheckoutReq("idem-"+tc.name))
				require.Error(t, err)
				appErr, ok := numan_error.AsAppError(err)
				require.True(t, ok)
				assert.Equal(t, tc.wantStatus, appErr.HTTPStatus)
				assert.Equal(t, tc.wantCode, appErr.Code)
				assert.Empty(t, h.gw.checkoutCmds, "PSP MUST NEVER be called when Gate #1 blocks checkout")
			})
		}

		// Approved MUST succeed
		h := newBillingTestHarness(t)
		h.svc.deps.GetSignupRiskStatus = func(_ context.Context, _ int64) (int, error) {
			return variables.SignupRiskStatusApproved, nil
		}
		resp, err := h.svc.CreateCheckout(ctx, 42, "FR", "iph", "uah", "alice@numan.test", validCheckoutReq("idem-approved"))
		require.NoError(t, err)
		assert.Greater(t, resp.CheckoutID, int64(0))
		assert.Len(t, h.gw.checkoutCmds, 1)
	})

	t.Run("gate2_webhook_refuses_entitlement_activation_if_not_approved", func(t *testing.T) {
		h := newBillingTestHarness(t)
		// Step 1: checkout initially approved
		h.svc.deps.GetSignupRiskStatus = func(_ context.Context, _ int64) (int, error) {
			return variables.SignupRiskStatusApproved, nil
		}
		checkoutResp, err := h.svc.CreateCheckout(ctx, 42, "FR", "iph", "uah", "alice@numan.test", validCheckoutReq("idem-gate2"))
		require.NoError(t, err)
		require.Greater(t, checkoutResp.CheckoutID, int64(0))

		// Step 2: before settlement webhook arrives, user risk status is NOT approved (e.g. rejected/pending)
		h.svc.deps.GetSignupRiskStatusForUpdateTx = func(_ context.Context, _ *sql.Tx, _ int64) (int, error) {
			return variables.SignupRiskStatusRejected, nil
		}

		h.mu.Lock()
		chk := h.checkouts[checkoutResp.CheckoutID]
		h.mu.Unlock()

		ack, errWh := h.svc.ProcessCanonicalWebhook(ctx, billing_models.CanonicalWebhookEvent{
			Version:         billing_models.ContractVersionV1,
			Provider:        billing_models.ProviderGoCardless,
			EventID:         "evt-nl6-blocked-1",
			EventType:       billing_models.EventPaymentSettled,
			ExternalRefID:   chk.ExternalRefID,
			AmountMinor:     999,
			Currency:        billing_models.CurrencyEUR,
			BankCountryCode: "FR",
			IBANHash:        "iban_nl6_1",
			OccurredAtMs:    h.now.UnixMilli(),
		})
		require.NoError(t, errWh)
		assert.Equal(t, "blocked_signup_risk", ack.Status)

		// Verify NO subscription/entitlement was activated!
		h.mu.Lock()
		defer h.mu.Unlock()
		assert.Empty(t, h.subs, "Gate #2 MUST prevent subscription/entitlement creation when signup risk is not approved")
		assert.Empty(t, h.entitlements, "Gate #2 MUST NEVER publish an active entitlement when signup risk is not approved")
	})
}
