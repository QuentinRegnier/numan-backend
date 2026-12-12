package billing_models

import (
	"math"
	"strings"
	"sync/atomic"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
)

// DynamicVarBillingSubscriptionGracePeriod is the canonical dynamic-variable key
// (managed in Redis via server/internal/variables and PATCH /admin/variables/update)
// configuring the operational post-period-end subscription access grace window on the main backend.
// It uses standard Go duration syntax (e.g. "0s", "30m", "24h", "168h") and defaults to 0s.
const (
	DynamicVarBillingSubscriptionGracePeriod = "BILLING_SUBSCRIPTION_GRACE_PERIOD"

	// MaxSubscriptionGracePeriod caps grace duration at 100 years to prevent int64 duration overflow.
	MaxSubscriptionGracePeriod = 100 * 365 * 24 * time.Hour
)

var configuredGracePeriodNs atomic.Int64

// ParseSubscriptionGracePeriod strictly parses a Go duration string for BILLING_SUBSCRIPTION_GRACE_PERIOD.
// Empty, malformed, negative, or out-of-bounds values fail closed with a BadRequest error.
func ParseSubscriptionGracePeriod(raw string) (time.Duration, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return 0, numan_error.NewBadRequest(
			numan_error.CodeInvalidPayload,
			"BILLING_SUBSCRIPTION_GRACE_PERIOD cannot be empty.",
			nil,
		)
	}
	d, err := time.ParseDuration(trimmed)
	if err != nil {
		return 0, numan_error.NewBadRequest(
			numan_error.CodeInvalidPayload,
			"Invalid BILLING_SUBSCRIPTION_GRACE_PERIOD duration syntax.",
			err,
		)
	}
	if d < 0 {
		return 0, numan_error.NewBadRequest(
			numan_error.CodeInvalidPayload,
			"BILLING_SUBSCRIPTION_GRACE_PERIOD must be non-negative.",
			nil,
		)
	}
	if d > MaxSubscriptionGracePeriod {
		return 0, numan_error.NewBadRequest(
			numan_error.CodeInvalidPayload,
			"BILLING_SUBSCRIPTION_GRACE_PERIOD exceeds maximum safe duration.",
			nil,
		)
	}
	return d, nil
}

// SubscriptionGracePeriod returns the currently synchronized non-negative subscription grace duration.
// Defaults safely to 0s if uninitialized or out of bounds.
func SubscriptionGracePeriod() time.Duration {
	ns := configuredGracePeriodNs.Load()
	if ns < 0 || time.Duration(ns) > MaxSubscriptionGracePeriod {
		return 0
	}
	return time.Duration(ns)
}

// SetSubscriptionGracePeriod atomically updates the process-wide subscription grace duration.
// Called by the Redis dynamic-variable hot-reload hook (and deterministic tests).
func SetSubscriptionGracePeriod(d time.Duration) error {
	if d < 0 {
		return numan_error.NewBadRequest(
			numan_error.CodeInvalidPayload,
			"BILLING_SUBSCRIPTION_GRACE_PERIOD must be non-negative.",
			nil,
		)
	}
	if d > MaxSubscriptionGracePeriod {
		return numan_error.NewBadRequest(
			numan_error.CodeInvalidPayload,
			"BILLING_SUBSCRIPTION_GRACE_PERIOD exceeds maximum safe duration.",
			nil,
		)
	}
	configuredGracePeriodNs.Store(int64(d))
	return nil
}

// TierRank maps a canonical entitlement tier to its ordered privilege level.
func TierRank(tier string) int {
	switch strings.ToLower(strings.TrimSpace(tier)) {
	case TierFree:
		return 0
	case TierPlus:
		return 1
	case TierPremium:
		return 2
	default:
		return -1
	}
}

// HasMinimumTier reports whether actualTier meets or exceeds requiredMinTier.
// Fails closed if either tier is unknown.
func HasMinimumTier(actualTier, requiredMinTier string) bool {
	actualRank := TierRank(actualTier)
	reqRank := TierRank(requiredMinTier)
	if actualRank < 0 || reqRank < 0 {
		return false
	}
	return actualRank >= reqRank
}

// EvaluateEntitlementAt enforces deterministic time-based entitlement evaluation at nowMs using
// valid_until_ms + grace.Milliseconds().
//
// Invariants:
//   - revoked_chargeback, suspended, pending_mandate, expired, none, and unknown statuses ALWAYS
//     return TierFree immediately (grace NEVER extends revoked or suspended accounts).
//   - active, cancelled_at_period_end, and grace_period grant paid tier ONLY while
//     ValidUntilMs > 0 AND nowMs < ValidUntilMs + grace.Milliseconds().
//   - At the exact boundary nowMs == effectiveDeadline (and after), access is immediately downgraded
//     to TierFree even if background expiration jobs have not yet run.
func EvaluateEntitlementAt(view EntitlementView, grace time.Duration, nowMs int64) EntitlementView {
	out := view
	status := strings.TrimSpace(view.Status)
	tier := strings.ToLower(strings.TrimSpace(view.Tier))
	if TierRank(tier) < 0 {
		tier = TierFree
	}
	out.Tier = TierFree

	if grace < 0 {
		grace = 0
	}

	switch status {
	case SubStatusActive, SubStatusCancelledAtPeriodEnd:
		if view.ValidUntilMs <= 0 {
			out.Status = SubStatusExpired
			return out
		}
		deadline := addDurationMillisClamped(view.ValidUntilMs, grace)
		if nowMs < deadline {
			out.Tier = tier
			out.Status = status
			return out
		}
		out.Tier = TierFree
		out.Status = SubStatusExpired
		return out

	case SubStatusGracePeriod:
		if view.ValidUntilMs <= 0 {
			out.Status = SubStatusSuspended
			return out
		}
		// For grace_period, ValidUntilMs already holds the explicit GraceUntilMs deadline
		// (current_period_end / failure time + SEPAGracePeriodHours); never double-stack grace.
		if nowMs < view.ValidUntilMs {
			out.Tier = tier
			out.Status = SubStatusGracePeriod
			return out
		}
		out.Tier = TierFree
		out.Status = SubStatusSuspended
		return out

	case SubStatusRevokedChargeback, SubStatusSuspended, SubStatusPendingMandate, SubStatusExpired, "none":
		out.Tier = TierFree
		out.Status = status
		return out

	default:
		out.Tier = TierFree
		out.Status = SubStatusExpired
		return out
	}
}

func addDurationMillisClamped(baseMs int64, d time.Duration) int64 {
	addMs := d.Milliseconds()
	if addMs <= 0 {
		return baseMs
	}
	if baseMs > math.MaxInt64-addMs {
		return math.MaxInt64
	}
	return baseMs + addMs
}
