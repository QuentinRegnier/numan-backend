package cache_service

import (
	"context"
	"sync"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/billing_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg/metrics"
	repoMongo "github.com/QuentinRegnier/numan-backend/server/internal/repository/mongo"
	repoPostgres "github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	repoRedis "github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/vmihailenco/msgpack/v5"
)

var (
	billingClockMu sync.RWMutex
	billingClockFn = time.Now
)

// SetBillingClockForTest overrides the clock used for time-based entitlement evaluation in tests
// and returns a cleanup function that restores time.Now.
func SetBillingClockForTest(fn func() time.Time) func() {
	billingClockMu.Lock()
	prev := billingClockFn
	if fn != nil {
		billingClockFn = fn
	} else {
		billingClockFn = time.Now
	}
	billingClockMu.Unlock()
	return func() {
		billingClockMu.Lock()
		billingClockFn = prev
		billingClockMu.Unlock()
	}
}

func billingNowMs() int64 {
	billingClockMu.RLock()
	fn := billingClockFn
	billingClockMu.RUnlock()
	return fn().UTC().UnixMilli()
}

// BillingNowMs returns the current UTC timestamp in milliseconds using the billing clock
// (overridable via SetBillingClockForTest for deterministic boundary tests).
func BillingNowMs() int64 {
	return billingNowMs()
}

// GetUserEntitlement resolves a user's billing entitlement following the strict
// L1 Redis -> L2 Mongo -> L3 PostgreSQL pipeline with version-checked CAS promotion
// (anti-resurrection) and safe degradation on Redis or Mongo outage.
func GetUserEntitlement(ctx context.Context, userID int64) (billing_models.EntitlementView, error) {
	if userID <= 0 {
		return billing_models.EntitlementView{}, numan_error.NewBadRequest(
			numan_error.CodeInvalidPayload,
			"Valid user_id is required.",
			nil,
		)
	}

	var (
		observedVer int64
		l1Available = true
	)

	nowMs := billingNowMs()
	grace := billing_models.SubscriptionGracePeriod()

	// --- L1: Redis Core ---
	raw, curVer, found, errL1 := repoRedis.GetBillingEntitlementRaw(ctx, userID)
	if errL1 != nil {
		l1Available = false
		metrics.RecordBillingEntitlementCache("l1_degraded")
		numan_log.Warn(ctx).Err(errL1).Dep(numan_log.DepRedis).TargetUserID(userID).Msg("billing_entitlement_l1_read_degraded")
	} else {
		observedVer = curVer
		if found && len(raw) > 0 {
			var cached billing_models.EntitlementView
			if errUn := msgpack.Unmarshal(raw, &cached); errUn == nil && cached.UserID == userID {
				if curVer == 0 || cached.CacheVersion >= curVer {
					metrics.RecordBillingEntitlementCache("l1_hit")
					return billing_models.EvaluateEntitlementAt(cached, grace, nowMs), nil
				}
			}
		}
	}

	// --- L2: MongoDB (strictly non-authoritative warm cache) ---
	// When Redis L1 is unavailable OR Redis lost/evicted its version counter (observedVer == 0
	// while L2 holds a previously versioned document), we bypass L2 and read directly from
	// authoritative L3 PostgreSQL so revoked/chargeback entitlements can NEVER be resurrected.
	if l1Available {
		if l2View, okL2 := readBillingEntitlementL2(ctx, userID); okL2 {
			versionTrusted := (observedVer > 0 && l2View.CacheVersion >= observedVer) || (observedVer == 0 && l2View.CacheVersion == 0)
			if versionTrusted {
				metrics.RecordBillingEntitlementCache("l2_hit")
				l2View.CacheVersion = observedVer
				promoteBillingEntitlementL1(ctx, userID, observedVer, l2View)
				return billing_models.EvaluateEntitlementAt(l2View, grace, nowMs), nil
			}
		}
	}

	// --- L3: PostgreSQL (authoritative source of truth; fail-closed if unreachable) ---
	view, errPG := repoPostgres.FuncGetUserEntitlementPG(ctx, userID)
	if errPG != nil {
		return billing_models.EntitlementView{}, errPG
	}
	view.CacheVersion = observedVer
	metrics.RecordBillingEntitlementCache("l3_hit")

	// Never overwrite L2 Mongo with an unversioned (0) record during a Redis L1 outage.
	if l1Available && promoteBillingEntitlementL1(ctx, userID, observedVer, view) {
		upsertBillingEntitlementL2(ctx, view)
	}

	return billing_models.EvaluateEntitlementAt(view, grace, nowMs), nil
}

// PublishEntitlementUpdate atomically bumps the monotonic L1 entitlement version, writes the
// updated MsgPack projection to L1 Redis, and updates the non-authoritative L2 Mongo projection.
// Degrades safely if Redis or Mongo is temporarily unavailable.
func PublishEntitlementUpdate(ctx context.Context, view billing_models.EntitlementView) (int64, error) {
	if view.UserID <= 0 {
		return 0, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Valid user_id is required.", nil)
	}

	newVer, errL1 := repoRedis.BumpAndSetBillingEntitlement(ctx, view.UserID, func(ver int64) ([]byte, error) {
		v := view
		v.CacheVersion = ver
		return msgpack.Marshal(v)
	})
	if errL1 != nil {
		metrics.RecordBillingEntitlementCache("l1_degraded")
		numan_log.Warn(ctx).Err(errL1).Dep(numan_log.DepRedis).TargetUserID(view.UserID).Msg("billing_entitlement_l1_publish_degraded")
	} else {
		view.CacheVersion = newVer
	}

	metrics.RecordBillingEntitlementCache("updated")
	upsertBillingEntitlementL2(ctx, view)
	return newVer, nil
}

// InvalidateUserEntitlement atomically increments the user's L1 version and deletes both L1 Redis
// and L2 MongoDB projections so any in-flight stale read cannot resurrect old entitlements.
func InvalidateUserEntitlement(ctx context.Context, userID int64) (int64, error) {
	if userID <= 0 {
		return 0, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Valid user_id is required.", nil)
	}

	newVer, errL1 := repoRedis.BumpAndInvalidateBillingEntitlement(ctx, userID)
	if errL1 != nil {
		metrics.RecordBillingEntitlementCache("l1_degraded")
		numan_log.Warn(ctx).Err(errL1).Dep(numan_log.DepRedis).TargetUserID(userID).Msg("billing_entitlement_l1_invalidate_degraded")
	}

	deleteBillingEntitlementL2(ctx, userID)
	metrics.RecordBillingEntitlementCache("invalidated")
	return newVer, nil
}

func promoteBillingEntitlementL1(ctx context.Context, userID int64, expectedVersion int64, view billing_models.EntitlementView) bool {
	encoded, errEnc := msgpack.Marshal(view)
	if errEnc != nil {
		numan_log.Warn(ctx).Err(errEnc).TargetUserID(userID).Msg("billing_entitlement_msgpack_encode_failed")
		return false
	}
	written, errCAS := repoRedis.SetBillingEntitlementIfVersionCurrent(ctx, userID, expectedVersion, encoded)
	if errCAS != nil {
		metrics.RecordBillingEntitlementCache("l1_degraded")
		numan_log.Warn(ctx).Err(errCAS).Dep(numan_log.DepRedis).TargetUserID(userID).Msg("billing_entitlement_l1_cas_failed")
		return false
	}
	if !written {
		metrics.RecordBillingEntitlementCache("l1_cas_skipped")
		numan_log.Debug(ctx).Dep(numan_log.DepRedis).TargetUserID(userID).Int64("expected_version", expectedVersion).Msg("billing_entitlement_l1_cas_skipped")
		return false
	}
	return true
}

func readBillingEntitlementL2(ctx context.Context, userID int64) (billing_models.EntitlementView, bool) {
	if repoMongo.BillingEntitlements == nil || repoMongo.BillingEntitlements.DB == nil {
		return billing_models.EntitlementView{}, false
	}
	docs, err := repoMongo.BillingEntitlements.GetContext(ctx, map[string]any{"id": userID}, nil)
	if err != nil {
		numan_log.Warn(ctx).Err(err).Dep(numan_log.DepMongo).TargetUserID(userID).Msg("billing_entitlement_l2_read_degraded")
		return billing_models.EntitlementView{}, false
	}
	if len(docs) == 0 {
		return billing_models.EntitlementView{}, false
	}
	return decodeEntitlementMongoDoc(userID, docs[0])
}

func upsertBillingEntitlementL2(ctx context.Context, view billing_models.EntitlementView) {
	if repoMongo.BillingEntitlements == nil || repoMongo.BillingEntitlements.DB == nil {
		return
	}
	// Monotonic guard: never let a stale lower-version write overwrite a newer L2 document
	// (e.g. concurrent payment.settled v1 racing against payment.chargeback v2).
	if existing, ok := readBillingEntitlementL2(ctx, view.UserID); ok && existing.CacheVersion > view.CacheVersion {
		return
	}
	doc := map[string]any{
		"id":             view.UserID,
		"tier":           view.Tier,
		"status":         view.Status,
		"valid_until_ms": view.ValidUntilMs,
		"cache_version":  view.CacheVersion,
		"updated_at_ms":  view.UpdatedAtMs,
	}
	if err := repoMongo.BillingEntitlements.Set(doc); err != nil {
		numan_log.Warn(ctx).Err(err).Dep(numan_log.DepMongo).TargetUserID(view.UserID).Msg("billing_entitlement_l2_upsert_failed")
	}
}

func deleteBillingEntitlementL2(ctx context.Context, userID int64) {
	if repoMongo.BillingEntitlements == nil || repoMongo.BillingEntitlements.DB == nil {
		return
	}
	if err := repoMongo.BillingEntitlements.Delete(map[string]any{"id": userID}); err != nil {
		numan_log.Warn(ctx).Err(err).Dep(numan_log.DepMongo).TargetUserID(userID).Msg("billing_entitlement_l2_delete_failed")
	}
}

func decodeEntitlementMongoDoc(userID int64, doc map[string]any) (billing_models.EntitlementView, bool) {
	tier, _ := doc["tier"].(string)
	status, _ := doc["status"].(string)
	if tier == "" || status == "" {
		return billing_models.EntitlementView{}, false
	}
	return billing_models.EntitlementView{
		UserID:       extractInt64Any(doc["id"], userID),
		Tier:         tier,
		Status:       status,
		ValidUntilMs: extractInt64Any(doc["valid_until_ms"], 0),
		CacheVersion: extractInt64Any(doc["cache_version"], 0),
		UpdatedAtMs:  extractInt64Any(doc["updated_at_ms"], 0),
	}, true
}

func extractInt64Any(v any, fallback int64) int64 {
	switch n := v.(type) {
	case int64:
		return n
	case int32:
		return int64(n)
	case int:
		return int64(n)
	case float64:
		return int64(n)
	default:
		return fallback
	}
}
