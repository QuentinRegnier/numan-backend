package billing_service

import (
	"fmt"
	"strings"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/billing_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
)

// TransitionOutcome classifies a state machine transition evaluation.
type TransitionOutcome string

const (
	// TransitionAllowed indicates a valid forward state change that must be persisted.
	TransitionAllowed TransitionOutcome = "allowed"
	// TransitionNoOp indicates a duplicate or harmlessly out-of-order earlier event that must be ignored idempotently.
	TransitionNoOp TransitionOutcome = "noop"
	// TransitionInvalid indicates an illegal transition (including terminal state violations).
	TransitionInvalid TransitionOutcome = "invalid"
)

// validSubscriptionStatuses enumerates every canonical subscription lifecycle state.
var validSubscriptionStatuses = map[string]bool{
	billing_models.SubStatusPendingMandate:       true,
	billing_models.SubStatusActive:               true,
	billing_models.SubStatusGracePeriod:          true,
	billing_models.SubStatusCancelledAtPeriodEnd: true,
	billing_models.SubStatusSuspended:            true,
	billing_models.SubStatusRevokedChargeback:    true,
	billing_models.SubStatusExpired:              true,
}

// validPaymentStatuses enumerates every canonical payment lifecycle state.
var validPaymentStatuses = map[string]bool{
	billing_models.PayStatusInitiated:         true,
	billing_models.PayStatusPendingSettlement: true,
	billing_models.PayStatusSettled:           true,
	billing_models.PayStatusFailed:            true,
	billing_models.PayStatusPartiallyRefunded: true,
	billing_models.PayStatusRefunded:          true,
	billing_models.PayStatusChargeback:        true,
}

// validMandateStatuses enumerates every canonical mandate lifecycle state.
var validMandateStatuses = map[string]bool{
	billing_models.MandateStatusPending:   true,
	billing_models.MandateStatusActive:    true,
	billing_models.MandateStatusCancelled: true,
	billing_models.MandateStatusFailed:    true,
	billing_models.MandateStatusExpired:   true,
}

// subscriptionTransitionTable defines the complete, explicit transition matrix for subscriptions.
// Hard invariant: revoked_chargeback is strictly terminal for all non-chargeback transitions;
// a late payment.settled or mandate.active MUST NEVER reactivate revoked_chargeback.
var subscriptionTransitionTable = map[string]map[string]TransitionOutcome{
	billing_models.SubStatusPendingMandate: {
		billing_models.SubStatusPendingMandate:       TransitionNoOp,
		billing_models.SubStatusActive:               TransitionAllowed,
		billing_models.SubStatusGracePeriod:          TransitionInvalid,
		billing_models.SubStatusCancelledAtPeriodEnd: TransitionInvalid,
		billing_models.SubStatusSuspended:            TransitionAllowed,
		billing_models.SubStatusRevokedChargeback:    TransitionAllowed,
		billing_models.SubStatusExpired:              TransitionAllowed,
	},
	billing_models.SubStatusActive: {
		billing_models.SubStatusPendingMandate:       TransitionNoOp, // out-of-order mandate.created after mandate.active
		billing_models.SubStatusActive:               TransitionNoOp, // duplicate settlement / renewal keep-active
		billing_models.SubStatusGracePeriod:          TransitionAllowed,
		billing_models.SubStatusCancelledAtPeriodEnd: TransitionAllowed,
		billing_models.SubStatusSuspended:            TransitionAllowed,
		billing_models.SubStatusRevokedChargeback:    TransitionAllowed,
		billing_models.SubStatusExpired:              TransitionAllowed,
	},
	billing_models.SubStatusGracePeriod: {
		billing_models.SubStatusPendingMandate:       TransitionNoOp, // out-of-order mandate.created
		billing_models.SubStatusActive:               TransitionAllowed,
		billing_models.SubStatusGracePeriod:          TransitionNoOp, // repeated recoverable failure during grace
		billing_models.SubStatusCancelledAtPeriodEnd: TransitionAllowed,
		billing_models.SubStatusSuspended:            TransitionAllowed,
		billing_models.SubStatusRevokedChargeback:    TransitionAllowed,
		billing_models.SubStatusExpired:              TransitionAllowed,
	},
	billing_models.SubStatusCancelledAtPeriodEnd: {
		billing_models.SubStatusPendingMandate:       TransitionNoOp,    // out-of-order mandate.created
		billing_models.SubStatusActive:               TransitionNoOp,    // late settlement/mandate.active for already-cancelled period must not un-cancel
		billing_models.SubStatusGracePeriod:          TransitionInvalid, // cancelled subscriptions must never re-enter grace_period (prevents un-cancellation via grace->active)
		billing_models.SubStatusCancelledAtPeriodEnd: TransitionNoOp,
		billing_models.SubStatusSuspended:            TransitionAllowed,
		billing_models.SubStatusRevokedChargeback:    TransitionAllowed,
		billing_models.SubStatusExpired:              TransitionAllowed,
	},
	billing_models.SubStatusSuspended: {
		billing_models.SubStatusPendingMandate:       TransitionNoOp, // out-of-order mandate.created
		billing_models.SubStatusActive:               TransitionAllowed,
		billing_models.SubStatusGracePeriod:          TransitionInvalid,
		billing_models.SubStatusCancelledAtPeriodEnd: TransitionInvalid,
		billing_models.SubStatusSuspended:            TransitionNoOp,
		billing_models.SubStatusRevokedChargeback:    TransitionAllowed,
		billing_models.SubStatusExpired:              TransitionAllowed,
	},
	billing_models.SubStatusRevokedChargeback: {
		billing_models.SubStatusPendingMandate:       TransitionInvalid,
		billing_models.SubStatusActive:               TransitionInvalid,
		billing_models.SubStatusGracePeriod:          TransitionInvalid,
		billing_models.SubStatusCancelledAtPeriodEnd: TransitionInvalid,
		billing_models.SubStatusSuspended:            TransitionInvalid,
		billing_models.SubStatusRevokedChargeback:    TransitionNoOp,
		billing_models.SubStatusExpired:              TransitionInvalid,
	},
	billing_models.SubStatusExpired: {
		billing_models.SubStatusPendingMandate:       TransitionNoOp, // late out-of-order mandate.created
		billing_models.SubStatusActive:               TransitionInvalid,
		billing_models.SubStatusGracePeriod:          TransitionInvalid,
		billing_models.SubStatusCancelledAtPeriodEnd: TransitionInvalid,
		billing_models.SubStatusSuspended:            TransitionInvalid,
		billing_models.SubStatusRevokedChargeback:    TransitionAllowed, // delayed SEPA chargeback up to 8w/13m after expiry
		billing_models.SubStatusExpired:              TransitionNoOp,
	},
}

// paymentTransitionTable defines the complete, explicit transition matrix for payments.
// Hard invariant: chargeback is strictly terminal; out-of-order earlier states (e.g. pending after settled)
// are safely classified as TransitionNoOp.
var paymentTransitionTable = map[string]map[string]TransitionOutcome{
	billing_models.PayStatusInitiated: {
		billing_models.PayStatusInitiated:         TransitionNoOp,
		billing_models.PayStatusPendingSettlement: TransitionAllowed,
		billing_models.PayStatusSettled:           TransitionAllowed,
		billing_models.PayStatusFailed:            TransitionAllowed,
		billing_models.PayStatusPartiallyRefunded: TransitionInvalid,
		billing_models.PayStatusRefunded:          TransitionInvalid,
		billing_models.PayStatusChargeback:        TransitionAllowed,
	},
	billing_models.PayStatusPendingSettlement: {
		billing_models.PayStatusInitiated:         TransitionNoOp, // out-of-order earlier event
		billing_models.PayStatusPendingSettlement: TransitionNoOp,
		billing_models.PayStatusSettled:           TransitionAllowed,
		billing_models.PayStatusFailed:            TransitionAllowed,
		billing_models.PayStatusPartiallyRefunded: TransitionInvalid,
		billing_models.PayStatusRefunded:          TransitionInvalid,
		billing_models.PayStatusChargeback:        TransitionAllowed,
	},
	billing_models.PayStatusSettled: {
		billing_models.PayStatusInitiated:         TransitionNoOp, // out-of-order earlier event
		billing_models.PayStatusPendingSettlement: TransitionNoOp, // out-of-order payment.pending after payment.settled
		billing_models.PayStatusSettled:           TransitionNoOp, // duplicate settlement
		billing_models.PayStatusFailed:            TransitionInvalid,
		billing_models.PayStatusPartiallyRefunded: TransitionAllowed,
		billing_models.PayStatusRefunded:          TransitionAllowed,
		billing_models.PayStatusChargeback:        TransitionAllowed,
	},
	billing_models.PayStatusFailed: {
		billing_models.PayStatusInitiated:         TransitionNoOp, // out-of-order earlier event
		billing_models.PayStatusPendingSettlement: TransitionNoOp, // out-of-order payment.pending after payment.failed
		billing_models.PayStatusSettled:           TransitionInvalid,
		billing_models.PayStatusFailed:            TransitionNoOp,
		billing_models.PayStatusPartiallyRefunded: TransitionInvalid,
		billing_models.PayStatusRefunded:          TransitionInvalid,
		billing_models.PayStatusChargeback:        TransitionInvalid,
	},
	billing_models.PayStatusPartiallyRefunded: {
		billing_models.PayStatusInitiated:         TransitionNoOp,
		billing_models.PayStatusPendingSettlement: TransitionNoOp,
		billing_models.PayStatusSettled:           TransitionNoOp, // late settlement after partial refund
		billing_models.PayStatusFailed:            TransitionInvalid,
		billing_models.PayStatusPartiallyRefunded: TransitionAllowed, // subsequent partial refund while balance remains
		billing_models.PayStatusRefunded:          TransitionAllowed, // final refund exhausting remaining balance
		billing_models.PayStatusChargeback:        TransitionAllowed, // bank chargeback supersedes partial refund
	},
	billing_models.PayStatusRefunded: {
		billing_models.PayStatusInitiated:         TransitionNoOp,
		billing_models.PayStatusPendingSettlement: TransitionNoOp,
		billing_models.PayStatusSettled:           TransitionNoOp, // late out-of-order settlement after refund
		billing_models.PayStatusFailed:            TransitionInvalid,
		billing_models.PayStatusPartiallyRefunded: TransitionNoOp, // out-of-order partial refund after full refund
		billing_models.PayStatusRefunded:          TransitionNoOp,
		billing_models.PayStatusChargeback:        TransitionAllowed, // bank chargeback supersedes refund
	},
	billing_models.PayStatusChargeback: {
		billing_models.PayStatusInitiated:         TransitionInvalid,
		billing_models.PayStatusPendingSettlement: TransitionInvalid,
		billing_models.PayStatusSettled:           TransitionInvalid,
		billing_models.PayStatusFailed:            TransitionInvalid,
		billing_models.PayStatusPartiallyRefunded: TransitionInvalid,
		billing_models.PayStatusRefunded:          TransitionInvalid,
		billing_models.PayStatusChargeback:        TransitionNoOp,
	},
}

// mandateTransitionTable defines the explicit transition matrix for SEPA/Bacs/direct-debit mandates.
var mandateTransitionTable = map[string]map[string]TransitionOutcome{
	billing_models.MandateStatusPending: {
		billing_models.MandateStatusPending:   TransitionNoOp,
		billing_models.MandateStatusActive:    TransitionAllowed,
		billing_models.MandateStatusCancelled: TransitionAllowed,
		billing_models.MandateStatusFailed:    TransitionAllowed,
		billing_models.MandateStatusExpired:   TransitionAllowed,
	},
	billing_models.MandateStatusActive: {
		billing_models.MandateStatusPending:   TransitionNoOp, // out-of-order mandate.created after mandate.active
		billing_models.MandateStatusActive:    TransitionNoOp,
		billing_models.MandateStatusCancelled: TransitionAllowed,
		billing_models.MandateStatusFailed:    TransitionAllowed,
		billing_models.MandateStatusExpired:   TransitionAllowed,
	},
	billing_models.MandateStatusCancelled: {
		billing_models.MandateStatusPending:   TransitionNoOp,
		billing_models.MandateStatusActive:    TransitionInvalid,
		billing_models.MandateStatusCancelled: TransitionNoOp,
		billing_models.MandateStatusFailed:    TransitionInvalid,
		billing_models.MandateStatusExpired:   TransitionInvalid,
	},
	billing_models.MandateStatusFailed: {
		billing_models.MandateStatusPending:   TransitionNoOp,
		billing_models.MandateStatusActive:    TransitionInvalid,
		billing_models.MandateStatusCancelled: TransitionInvalid,
		billing_models.MandateStatusFailed:    TransitionNoOp,
		billing_models.MandateStatusExpired:   TransitionInvalid,
	},
	billing_models.MandateStatusExpired: {
		billing_models.MandateStatusPending:   TransitionNoOp,
		billing_models.MandateStatusActive:    TransitionInvalid,
		billing_models.MandateStatusCancelled: TransitionInvalid,
		billing_models.MandateStatusFailed:    TransitionInvalid,
		billing_models.MandateStatusExpired:   TransitionNoOp,
	},
}

// CanTransitionSubscription evaluates whether a subscription may transition from `from` to `to`.
// Returns TransitionAllowed (nil error), TransitionNoOp (nil error), or TransitionInvalid (CodeBillingInvalidTransition).
func CanTransitionSubscription(from, to string) (TransitionOutcome, error) {
	f := strings.TrimSpace(from)
	t := strings.TrimSpace(to)
	if !validSubscriptionStatuses[f] || !validSubscriptionStatuses[t] {
		return TransitionInvalid, numan_error.NewConflict(
			numan_error.CodeBillingInvalidTransition,
			fmt.Sprintf("Unknown subscription state transition from %q to %q.", f, t),
			nil,
		)
	}
	outcome, ok := subscriptionTransitionTable[f][t]
	if !ok || outcome == TransitionInvalid {
		return TransitionInvalid, numan_error.NewConflict(
			numan_error.CodeBillingInvalidTransition,
			fmt.Sprintf("Subscription transition from %s to %s is forbidden.", f, t),
			nil,
		)
	}
	return outcome, nil
}

// CanTransitionPayment evaluates whether a payment may transition from `from` to `to`.
// Returns TransitionAllowed (nil error), TransitionNoOp (nil error), or TransitionInvalid (CodeBillingInvalidTransition).
func CanTransitionPayment(from, to string) (TransitionOutcome, error) {
	f := strings.TrimSpace(from)
	t := strings.TrimSpace(to)
	if !validPaymentStatuses[f] || !validPaymentStatuses[t] {
		return TransitionInvalid, numan_error.NewConflict(
			numan_error.CodeBillingInvalidTransition,
			fmt.Sprintf("Unknown payment state transition from %q to %q.", f, t),
			nil,
		)
	}
	outcome, ok := paymentTransitionTable[f][t]
	if !ok || outcome == TransitionInvalid {
		return TransitionInvalid, numan_error.NewConflict(
			numan_error.CodeBillingInvalidTransition,
			fmt.Sprintf("Payment transition from %s to %s is forbidden.", f, t),
			nil,
		)
	}
	return outcome, nil
}

// CanTransitionMandate evaluates whether a mandate may transition from `from` to `to`.
func CanTransitionMandate(from, to string) (TransitionOutcome, error) {
	f := strings.TrimSpace(from)
	t := strings.TrimSpace(to)
	if !validMandateStatuses[f] || !validMandateStatuses[t] {
		return TransitionInvalid, numan_error.NewConflict(
			numan_error.CodeBillingInvalidTransition,
			fmt.Sprintf("Unknown mandate state transition from %q to %q.", f, t),
			nil,
		)
	}
	outcome, ok := mandateTransitionTable[f][t]
	if !ok || outcome == TransitionInvalid {
		return TransitionInvalid, numan_error.NewConflict(
			numan_error.CodeBillingInvalidTransition,
			fmt.Sprintf("Mandate transition from %s to %s is forbidden.", f, t),
			nil,
		)
	}
	return outcome, nil
}

// IsSubscriptionTerminal reports whether a subscription status cannot return to active.
func IsSubscriptionTerminal(status string) bool {
	return status == billing_models.SubStatusRevokedChargeback || status == billing_models.SubStatusExpired
}

// TargetSubscriptionStatusForEvent maps a canonical webhook event type to its target subscription state.
// Returns ("", false) for events that do not directly dictate a subscription transition (e.g. payment.pending, mandate.active).
// Hard invariant: mandate.active confirms bank mandate authorization only and MUST NOT grant paid access
// before payment.settled confirms actual settlement (prevents unpaid access and double-period grants).
func TargetSubscriptionStatusForEvent(eventType string) (string, bool) {
	switch strings.TrimSpace(eventType) {
	case billing_models.EventMandateCreated:
		return billing_models.SubStatusPendingMandate, true
	case billing_models.EventPaymentSettled:
		return billing_models.SubStatusActive, true
	case billing_models.EventPaymentFailedRecover:
		return billing_models.SubStatusGracePeriod, true
	case billing_models.EventMandateFailed, billing_models.EventPaymentFailedPermanent, billing_models.EventMandateCancelled:
		return billing_models.SubStatusSuspended, true
	case billing_models.EventMandateExpired:
		return billing_models.SubStatusExpired, true
	case billing_models.EventPaymentChargeback:
		return billing_models.SubStatusRevokedChargeback, true
	default:
		return "", false
	}
}

// TargetPaymentStatusForEvent maps a canonical payment webhook event type to its target payment state.
func TargetPaymentStatusForEvent(eventType string) (string, bool) {
	switch strings.TrimSpace(eventType) {
	case billing_models.EventPaymentPending:
		return billing_models.PayStatusPendingSettlement, true
	case billing_models.EventPaymentSettled:
		return billing_models.PayStatusSettled, true
	case billing_models.EventPaymentFailedRecover, billing_models.EventPaymentFailedPermanent:
		return billing_models.PayStatusFailed, true
	case billing_models.EventPaymentRefunded:
		return billing_models.PayStatusRefunded, true
	case billing_models.EventPaymentChargeback:
		return billing_models.PayStatusChargeback, true
	default:
		return "", false
	}
}

// DeriveEntitlement computes the authoritative EntitlementView projection from a SubscriptionRecord at `nowMs`.
// Fail-closed: revoked_chargeback, suspended, pending_mandate, expired, and elapsed periods always yield TierFree.
func DeriveEntitlement(sub billing_models.SubscriptionRecord, nowMs int64) billing_models.EntitlementView {
	var userID int64
	if sub.UserID != nil {
		userID = *sub.UserID
	}

	updatedAt := nowMs
	if updatedAt <= 0 {
		updatedAt = sub.UpdatedAtMs
	}

	tier := strings.TrimSpace(sub.Tier)
	if tier == "" {
		tier = billing_models.TierFree
	}

	view := billing_models.EntitlementView{
		UserID:       userID,
		Tier:         billing_models.TierFree,
		Status:       sub.Status,
		ValidUntilMs: 0,
		CacheVersion: sub.Version,
		UpdatedAtMs:  updatedAt,
	}

	grace := billing_models.SubscriptionGracePeriod()

	switch sub.Status {
	case billing_models.SubStatusActive, billing_models.SubStatusCancelledAtPeriodEnd:
		view.Tier = tier
		view.Status = sub.Status
		view.ValidUntilMs = sub.CurrentPeriodEndMs
		return billing_models.EvaluateEntitlementAt(view, grace, nowMs)

	case billing_models.SubStatusGracePeriod:
		if sub.GraceUntilMs > 0 && nowMs < sub.GraceUntilMs {
			view.Tier = tier
			view.Status = billing_models.SubStatusGracePeriod
			view.ValidUntilMs = sub.GraceUntilMs
			return view
		}
		view.Tier = billing_models.TierFree
		view.Status = billing_models.SubStatusSuspended
		view.ValidUntilMs = sub.GraceUntilMs
		return view

	case billing_models.SubStatusRevokedChargeback,
		billing_models.SubStatusSuspended,
		billing_models.SubStatusPendingMandate,
		billing_models.SubStatusExpired:
		view.Tier = billing_models.TierFree
		view.Status = sub.Status
		view.ValidUntilMs = 0
		return view

	default:
		view.Tier = billing_models.TierFree
		view.Status = billing_models.SubStatusExpired
		view.ValidUntilMs = 0
		return view
	}
}
