package billing_service

import (
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/billing_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/stretchr/testify/require"
)

func TestPlanCatalogLookupAndPricing(t *testing.T) {
	plans := ListPlans()
	require.GreaterOrEqual(t, len(plans), 6)

	for _, p := range plans {
		lookedUp, err := LookupPlan(p.PlanCode)
		require.NoError(t, err)
		require.Equal(t, p, lookedUp)
		require.Greater(t, p.PeriodDays, 0)

		for _, cur := range []string{billing_models.CurrencyEUR, billing_models.CurrencyGBP, billing_models.CurrencyCHF} {
			amt, amtErr := PlanGrossAmountMinor(p, cur)
			require.NoError(t, amtErr)
			require.Greater(t, amt, int64(0))
		}
	}

	_, err := LookupPlan("nonexistent_plan")
	require.Error(t, err)
	appErr, ok := numan_error.AsAppError(err)
	require.True(t, ok)
	require.Equal(t, numan_error.CodeInvalidPayload, appErr.Code)

	plusMonthly, err := LookupPlan("  PLUS_MONTHLY ")
	require.NoError(t, err)
	require.Equal(t, billing_models.TierPlus, plusMonthly.Tier)
	require.Equal(t, billing_models.ModeRecurring, plusMonthly.Mode)

	_, err = PlanGrossAmountMinor(plusMonthly, "USD")
	require.Error(t, err)
}

func TestSubscriptionStateMachine_RevokedChargebackIsStrictlyTerminal(t *testing.T) {
	allStates := []string{
		billing_models.SubStatusPendingMandate,
		billing_models.SubStatusActive,
		billing_models.SubStatusGracePeriod,
		billing_models.SubStatusCancelledAtPeriodEnd,
		billing_models.SubStatusSuspended,
		billing_models.SubStatusRevokedChargeback,
		billing_models.SubStatusExpired,
	}

	for _, target := range allStates {
		outcome, err := CanTransitionSubscription(billing_models.SubStatusRevokedChargeback, target)
		if target == billing_models.SubStatusRevokedChargeback {
			require.NoError(t, err, "duplicate chargeback must be NoOp")
			require.Equal(t, TransitionNoOp, outcome)
			continue
		}
		require.Error(t, err, "revoked_chargeback must NEVER transition to %s", target)
		require.Equal(t, TransitionInvalid, outcome)
		appErr, ok := numan_error.AsAppError(err)
		require.True(t, ok)
		require.Equal(t, numan_error.CodeBillingInvalidTransition, appErr.Code)
	}

	// Specifically verify late payment.settled NEVER reactivates revoked_chargeback,
	// and mandate.active NEVER maps directly to SubStatusActive (entitlement requires settlement).
	target, hasTarget := TargetSubscriptionStatusForEvent(billing_models.EventPaymentSettled)
	require.True(t, hasTarget)
	require.Equal(t, billing_models.SubStatusActive, target)

	outcome, err := CanTransitionSubscription(billing_models.SubStatusRevokedChargeback, target)
	require.Error(t, err)
	require.Equal(t, TransitionInvalid, outcome)
	appErr, ok := numan_error.AsAppError(err)
	require.True(t, ok)
	require.Equal(t, numan_error.CodeBillingInvalidTransition, appErr.Code)

	_, hasMandateTarget := TargetSubscriptionStatusForEvent(billing_models.EventMandateActive)
	require.False(t, hasMandateTarget, "mandate.active must not grant active subscription access before payment.settled")

	// Cancelled-at-period-end MUST NOT transition to grace_period (closes un-cancellation loophole).
	cancelToGrace, err := CanTransitionSubscription(billing_models.SubStatusCancelledAtPeriodEnd, billing_models.SubStatusGracePeriod)
	require.Error(t, err)
	require.Equal(t, TransitionInvalid, cancelToGrace)

	require.True(t, IsSubscriptionTerminal(billing_models.SubStatusRevokedChargeback))
	require.True(t, IsSubscriptionTerminal(billing_models.SubStatusExpired))
	require.False(t, IsSubscriptionTerminal(billing_models.SubStatusActive))
	require.False(t, IsSubscriptionTerminal(billing_models.SubStatusGracePeriod))
}

func TestSubscriptionStateMachine_ValidAndOutOfOrderTransitions(t *testing.T) {
	cases := []struct {
		name     string
		from     string
		to       string
		expected TransitionOutcome
		wantErr  bool
	}{
		// Happy forward transitions
		{"pending_to_active", billing_models.SubStatusPendingMandate, billing_models.SubStatusActive, TransitionAllowed, false},
		{"pending_to_suspended", billing_models.SubStatusPendingMandate, billing_models.SubStatusSuspended, TransitionAllowed, false},
		{"pending_to_expired", billing_models.SubStatusPendingMandate, billing_models.SubStatusExpired, TransitionAllowed, false},
		{"active_to_grace", billing_models.SubStatusActive, billing_models.SubStatusGracePeriod, TransitionAllowed, false},
		{"active_to_cancel_at_period_end", billing_models.SubStatusActive, billing_models.SubStatusCancelledAtPeriodEnd, TransitionAllowed, false},
		{"active_to_suspended", billing_models.SubStatusActive, billing_models.SubStatusSuspended, TransitionAllowed, false},
		{"active_to_revoked_chargeback", billing_models.SubStatusActive, billing_models.SubStatusRevokedChargeback, TransitionAllowed, false},
		{"active_to_expired", billing_models.SubStatusActive, billing_models.SubStatusExpired, TransitionAllowed, false},
		{"grace_to_active_recovery", billing_models.SubStatusGracePeriod, billing_models.SubStatusActive, TransitionAllowed, false},
		{"grace_to_suspended", billing_models.SubStatusGracePeriod, billing_models.SubStatusSuspended, TransitionAllowed, false},
		{"grace_to_revoked_chargeback", billing_models.SubStatusGracePeriod, billing_models.SubStatusRevokedChargeback, TransitionAllowed, false},
		{"cancelled_to_expired", billing_models.SubStatusCancelledAtPeriodEnd, billing_models.SubStatusExpired, TransitionAllowed, false},
		{"cancelled_to_chargeback", billing_models.SubStatusCancelledAtPeriodEnd, billing_models.SubStatusRevokedChargeback, TransitionAllowed, false},
		{"suspended_to_active_retry", billing_models.SubStatusSuspended, billing_models.SubStatusActive, TransitionAllowed, false},
		{"suspended_to_chargeback", billing_models.SubStatusSuspended, billing_models.SubStatusRevokedChargeback, TransitionAllowed, false},
		{"expired_to_delayed_chargeback", billing_models.SubStatusExpired, billing_models.SubStatusRevokedChargeback, TransitionAllowed, false},

		// Out-of-order / idempotent NoOps
		{"out_of_order_mandate_created_after_active", billing_models.SubStatusActive, billing_models.SubStatusPendingMandate, TransitionNoOp, false},
		{"out_of_order_mandate_created_after_grace", billing_models.SubStatusGracePeriod, billing_models.SubStatusPendingMandate, TransitionNoOp, false},
		{"out_of_order_mandate_created_after_cancelled", billing_models.SubStatusCancelledAtPeriodEnd, billing_models.SubStatusPendingMandate, TransitionNoOp, false},
		{"late_settlement_after_cancel_at_period_end", billing_models.SubStatusCancelledAtPeriodEnd, billing_models.SubStatusActive, TransitionNoOp, false},
		{"duplicate_active", billing_models.SubStatusActive, billing_models.SubStatusActive, TransitionNoOp, false},
		{"duplicate_grace", billing_models.SubStatusGracePeriod, billing_models.SubStatusGracePeriod, TransitionNoOp, false},

		// Forbidden transitions
		{"pending_to_grace_forbidden", billing_models.SubStatusPendingMandate, billing_models.SubStatusGracePeriod, TransitionInvalid, true},
		{"pending_to_cancelled_period_end_forbidden", billing_models.SubStatusPendingMandate, billing_models.SubStatusCancelledAtPeriodEnd, TransitionInvalid, true},
		{"expired_to_active_forbidden", billing_models.SubStatusExpired, billing_models.SubStatusActive, TransitionInvalid, true},
		{"suspended_to_grace_forbidden", billing_models.SubStatusSuspended, billing_models.SubStatusGracePeriod, TransitionInvalid, true},
		{"unknown_from", "ghost_state", billing_models.SubStatusActive, TransitionInvalid, true},
		{"unknown_to", billing_models.SubStatusActive, "ghost_state", TransitionInvalid, true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			outcome, err := CanTransitionSubscription(tc.from, tc.to)
			require.Equal(t, tc.expected, outcome)
			if tc.wantErr {
				require.Error(t, err)
				appErr, ok := numan_error.AsAppError(err)
				require.True(t, ok)
				require.Equal(t, numan_error.CodeBillingInvalidTransition, appErr.Code)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestPaymentStateMachine_TransitionsAndInvariants(t *testing.T) {
	cases := []struct {
		name     string
		from     string
		to       string
		expected TransitionOutcome
		wantErr  bool
	}{
		// Normal progression
		{"initiated_to_pending", billing_models.PayStatusInitiated, billing_models.PayStatusPendingSettlement, TransitionAllowed, false},
		{"initiated_to_settled_fastpath", billing_models.PayStatusInitiated, billing_models.PayStatusSettled, TransitionAllowed, false},
		{"pending_to_settled", billing_models.PayStatusPendingSettlement, billing_models.PayStatusSettled, TransitionAllowed, false},
		{"pending_to_failed", billing_models.PayStatusPendingSettlement, billing_models.PayStatusFailed, TransitionAllowed, false},
		{"settled_to_refunded", billing_models.PayStatusSettled, billing_models.PayStatusRefunded, TransitionAllowed, false},
		{"settled_to_chargeback", billing_models.PayStatusSettled, billing_models.PayStatusChargeback, TransitionAllowed, false},
		{"refunded_to_chargeback", billing_models.PayStatusRefunded, billing_models.PayStatusChargeback, TransitionAllowed, false},

		// Out-of-order & idempotent NoOps
		{"out_of_order_pending_after_settled", billing_models.PayStatusSettled, billing_models.PayStatusPendingSettlement, TransitionNoOp, false},
		{"out_of_order_initiated_after_settled", billing_models.PayStatusSettled, billing_models.PayStatusInitiated, TransitionNoOp, false},
		{"out_of_order_pending_after_failed", billing_models.PayStatusFailed, billing_models.PayStatusPendingSettlement, TransitionNoOp, false},
		{"out_of_order_settled_after_refunded", billing_models.PayStatusRefunded, billing_models.PayStatusSettled, TransitionNoOp, false},
		{"duplicate_settled", billing_models.PayStatusSettled, billing_models.PayStatusSettled, TransitionNoOp, false},
		{"duplicate_chargeback", billing_models.PayStatusChargeback, billing_models.PayStatusChargeback, TransitionNoOp, false},

		// Hard invariants / forbidden transitions
		{"chargeback_to_settled_forbidden", billing_models.PayStatusChargeback, billing_models.PayStatusSettled, TransitionInvalid, true},
		{"chargeback_to_pending_forbidden", billing_models.PayStatusChargeback, billing_models.PayStatusPendingSettlement, TransitionInvalid, true},
		{"chargeback_to_refunded_forbidden", billing_models.PayStatusChargeback, billing_models.PayStatusRefunded, TransitionInvalid, true},
		{"settled_to_failed_forbidden", billing_models.PayStatusSettled, billing_models.PayStatusFailed, TransitionInvalid, true},
		{"failed_to_settled_forbidden", billing_models.PayStatusFailed, billing_models.PayStatusSettled, TransitionInvalid, true},
		{"initiated_to_refunded_forbidden", billing_models.PayStatusInitiated, billing_models.PayStatusRefunded, TransitionInvalid, true},
		{"pending_to_refunded_forbidden", billing_models.PayStatusPendingSettlement, billing_models.PayStatusRefunded, TransitionInvalid, true},
		{"unknown_payment_state", "bogus", billing_models.PayStatusSettled, TransitionInvalid, true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			outcome, err := CanTransitionPayment(tc.from, tc.to)
			require.Equal(t, tc.expected, outcome)
			if tc.wantErr {
				require.Error(t, err)
				appErr, ok := numan_error.AsAppError(err)
				require.True(t, ok)
				require.Equal(t, numan_error.CodeBillingInvalidTransition, appErr.Code)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestMandateStateMachine(t *testing.T) {
	outcome, err := CanTransitionMandate(billing_models.MandateStatusPending, billing_models.MandateStatusActive)
	require.NoError(t, err)
	require.Equal(t, TransitionAllowed, outcome)

	// Out-of-order mandate.created after mandate.active is NoOp
	outcome, err = CanTransitionMandate(billing_models.MandateStatusActive, billing_models.MandateStatusPending)
	require.NoError(t, err)
	require.Equal(t, TransitionNoOp, outcome)

	// Cancelled mandate cannot become active again
	outcome, err = CanTransitionMandate(billing_models.MandateStatusCancelled, billing_models.MandateStatusActive)
	require.Error(t, err)
	require.Equal(t, TransitionInvalid, outcome)
}

func TestDeriveEntitlement(t *testing.T) {
	uid := int64(42)
	const now int64 = 1_750_000_000_000
	const future int64 = now + 86_400_000
	const past int64 = now - 1_000

	t.Run("active_within_period", func(t *testing.T) {
		view := DeriveEntitlement(billing_models.SubscriptionRecord{
			UserID:             &uid,
			Tier:               billing_models.TierPremium,
			Status:             billing_models.SubStatusActive,
			CurrentPeriodEndMs: future,
			Version:            7,
		}, now)
		require.Equal(t, uid, view.UserID)
		require.Equal(t, billing_models.TierPremium, view.Tier)
		require.Equal(t, billing_models.SubStatusActive, view.Status)
		require.Equal(t, future, view.ValidUntilMs)
		require.Equal(t, int64(7), view.CacheVersion)
		require.Equal(t, now, view.UpdatedAtMs)
	})

	t.Run("active_past_period_end_drops_to_free", func(t *testing.T) {
		view := DeriveEntitlement(billing_models.SubscriptionRecord{
			UserID:             &uid,
			Tier:               billing_models.TierPremium,
			Status:             billing_models.SubStatusActive,
			CurrentPeriodEndMs: past,
			Version:            8,
		}, now)
		require.Equal(t, billing_models.TierFree, view.Tier)
		require.Equal(t, billing_models.SubStatusExpired, view.Status)
	})

	t.Run("cancelled_at_period_end_keeps_access_until_end", func(t *testing.T) {
		view := DeriveEntitlement(billing_models.SubscriptionRecord{
			UserID:             &uid,
			Tier:               billing_models.TierPlus,
			Status:             billing_models.SubStatusCancelledAtPeriodEnd,
			CurrentPeriodEndMs: future,
			Version:            9,
		}, now)
		require.Equal(t, billing_models.TierPlus, view.Tier)
		require.Equal(t, billing_models.SubStatusCancelledAtPeriodEnd, view.Status)
		require.Equal(t, future, view.ValidUntilMs)

		expiredView := DeriveEntitlement(billing_models.SubscriptionRecord{
			UserID:             &uid,
			Tier:               billing_models.TierPlus,
			Status:             billing_models.SubStatusCancelledAtPeriodEnd,
			CurrentPeriodEndMs: past,
			Version:            9,
		}, now)
		require.Equal(t, billing_models.TierFree, expiredView.Tier)
		require.Equal(t, billing_models.SubStatusExpired, expiredView.Status)
	})

	t.Run("grace_period_keeps_access_until_grace_deadline", func(t *testing.T) {
		view := DeriveEntitlement(billing_models.SubscriptionRecord{
			UserID:       &uid,
			Tier:         billing_models.TierPremium,
			Status:       billing_models.SubStatusGracePeriod,
			GraceUntilMs: future,
			Version:      10,
		}, now)
		require.Equal(t, billing_models.TierPremium, view.Tier)
		require.Equal(t, billing_models.SubStatusGracePeriod, view.Status)
		require.Equal(t, future, view.ValidUntilMs)

		lapsedView := DeriveEntitlement(billing_models.SubscriptionRecord{
			UserID:       &uid,
			Tier:         billing_models.TierPremium,
			Status:       billing_models.SubStatusGracePeriod,
			GraceUntilMs: past,
			Version:      10,
		}, now)
		require.Equal(t, billing_models.TierFree, lapsedView.Tier)
		require.Equal(t, billing_models.SubStatusSuspended, lapsedView.Status)
	})

	t.Run("revoked_chargeback_immediately_free_even_with_future_period", func(t *testing.T) {
		view := DeriveEntitlement(billing_models.SubscriptionRecord{
			UserID:             &uid,
			Tier:               billing_models.TierPremium,
			Status:             billing_models.SubStatusRevokedChargeback,
			CurrentPeriodEndMs: future,
			GraceUntilMs:       future,
			Version:            11,
		}, now)
		require.Equal(t, billing_models.TierFree, view.Tier)
		require.Equal(t, billing_models.SubStatusRevokedChargeback, view.Status)
		require.Equal(t, int64(0), view.ValidUntilMs)
	})

	t.Run("pending_suspended_expired_always_free", func(t *testing.T) {
		for _, status := range []string{
			billing_models.SubStatusPendingMandate,
			billing_models.SubStatusSuspended,
			billing_models.SubStatusExpired,
		} {
			view := DeriveEntitlement(billing_models.SubscriptionRecord{
				UserID:             &uid,
				Tier:               billing_models.TierPlus,
				Status:             status,
				CurrentPeriodEndMs: future,
			}, now)
			require.Equal(t, billing_models.TierFree, view.Tier)
			require.Equal(t, status, view.Status)
			require.Equal(t, int64(0), view.ValidUntilMs)
		}
	})
}
