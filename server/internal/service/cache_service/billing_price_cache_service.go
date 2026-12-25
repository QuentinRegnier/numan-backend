package cache_service

import (
	"context"
	json "github.com/goccy/go-json"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/billing_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	repoRedis "github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/vmihailenco/msgpack/v5"
)

// BillingPriceSyncEvent is broadcast over Redis Pub/Sub (BillingPriceSync) whenever a price catalog
// entry is created, updated, or deactivated so peer API replicas observe changes promptly.
type BillingPriceSyncEvent struct {
	PriceID     string `json:"price_id"`
	Version     int64  `json:"version"`
	Action      string `json:"action"`
	UpdatedAtMs int64  `json:"updated_at_ms"`
}

// GetCachedPrice retrieves a raw PriceRecord from L1 Redis along with the observed monotonic invalidation version.
// Degrades safely to (nil, 0, false) on Redis outage or corrupt payload so callers fall through to PostgreSQL.
func GetCachedPrice(ctx context.Context, priceID string) (*billing_models.PriceRecord, int64, bool) {
	raw, ver, found, err := repoRedis.GetBillingPriceRaw(ctx, priceID)
	if err != nil {
		numan_log.Warn(ctx).Err(err).Dep(numan_log.DepRedis).Str("price_id", priceID).Msg("billing_price_cache_read_degraded")
		return nil, 0, false
	}
	if !found || len(raw) == 0 {
		return nil, ver, false
	}
	var rec billing_models.PriceRecord
	if errUn := msgpack.Unmarshal(raw, &rec); errUn != nil || rec.ID == "" {
		numan_log.Warn(ctx).Err(errUn).Dep(numan_log.DepRedis).Str("price_id", priceID).Msg("billing_price_cache_corrupt_payload")
		return nil, ver, false
	}
	return &rec, ver, true
}

// CachePriceIfVersionCurrent writes an authoritative PostgreSQL PriceRecord into L1 Redis using CAS
// against observedVer so a stale read can never resurrect an overwritten catalog entry.
func CachePriceIfVersionCurrent(ctx context.Context, observedVer int64, rec billing_models.PriceRecord) {
	encoded, errEnc := msgpack.Marshal(rec)
	if errEnc != nil {
		numan_log.Warn(ctx).Err(errEnc).Str("price_id", rec.ID).Msg("billing_price_cache_encode_failed")
		return
	}
	if _, err := repoRedis.SetBillingPriceIfVersionCurrent(ctx, rec.ID, observedVer, encoded); err != nil {
		numan_log.Warn(ctx).Err(err).Dep(numan_log.DepRedis).Str("price_id", rec.ID).Msg("billing_price_cache_write_degraded")
	}
}

// InvalidateAndBroadcastPrice atomically bumps the monotonic invalidation version for priceID,
// removes its cached PriceRecord from Redis, and broadcasts a BillingPriceSyncEvent over Pub/Sub.
// Returns an error if Redis invalidation or Pub/Sub broadcast fails so the durable PostgreSQL
// price_cache_outbox retains the event for guaranteed reconciliation retry.
func InvalidateAndBroadcastPrice(ctx context.Context, priceID string, priceVersion int64, action string) error {
	if _, err := repoRedis.BumpAndInvalidateBillingPrice(ctx, priceID); err != nil {
		numan_log.Warn(ctx).Err(err).Dep(numan_log.DepRedis).Str("price_id", priceID).Msg("billing_price_cache_invalidate_degraded")
		return err
	}
	evt := BillingPriceSyncEvent{
		PriceID:     priceID,
		Version:     priceVersion,
		Action:      action,
		UpdatedAtMs: domain.NowMillis(),
	}
	payload, errMarshal := json.Marshal(evt)
	if errMarshal != nil {
		return errMarshal
	}
	if errPub := repoRedis.PublishBillingPriceSync(ctx, payload); errPub != nil {
		numan_log.Warn(ctx).Err(errPub).Dep(numan_log.DepRedis).Str("price_id", priceID).Msg("billing_price_pubsub_publish_degraded")
		return errPub
	}
	return nil
}

// SubscribeBillingPriceSync exposes the cross-replica price catalog invalidation Pub/Sub channel.
func SubscribeBillingPriceSync(ctx context.Context) (<-chan []byte, context.CancelFunc) {
	return repoRedis.SubscribeBillingPriceSync(ctx)
}

// BuildResolvedPriceCacheKey delegates collision-free key construction to repository/redis.
func BuildResolvedPriceCacheKey(
	priceID string,
	priceVersion int64,
	currency string,
	pricingMode string,
	fxDate string,
	fxRateMicros int64,
	marginBps int64,
	roundingPolicy string,
) string {
	return repoRedis.BuildResolvedPriceCacheKey(
		priceID,
		priceVersion,
		currency,
		pricingMode,
		fxDate,
		fxRateMicros,
		marginBps,
		roundingPolicy,
	)
}

// GetCachedResolvedPrice fetches a currency-specific resolved commercial price from L1 Redis.
// Safely returns (nil, false) on miss or Redis outage.
func GetCachedResolvedPrice(ctx context.Context, cacheKey string) (*billing_models.ResolvedPrice, bool) {
	raw, found, err := repoRedis.GetResolvedPriceRaw(ctx, cacheKey)
	if err != nil {
		numan_log.Warn(ctx).Err(err).Dep(numan_log.DepRedis).Str("cache_key", cacheKey).Msg("billing_resolved_price_cache_read_degraded")
		return nil, false
	}
	if !found || len(raw) == 0 {
		return nil, false
	}
	var rp billing_models.ResolvedPrice
	if errUn := msgpack.Unmarshal(raw, &rp); errUn != nil || rp.PriceID == "" || rp.AmountMinor <= 0 {
		numan_log.Warn(ctx).Err(errUn).Dep(numan_log.DepRedis).Str("cache_key", cacheKey).Msg("billing_resolved_price_cache_corrupt")
		return nil, false
	}
	return &rp, true
}

// SetCachedResolvedPrice stores a currency-specific resolved commercial price in L1 Redis with short-lived TTL.
func SetCachedResolvedPrice(ctx context.Context, cacheKey string, rp billing_models.ResolvedPrice, ttl time.Duration) {
	if rp.PriceID == "" || rp.AmountMinor <= 0 {
		return
	}
	encoded, errEnc := msgpack.Marshal(rp)
	if errEnc != nil {
		numan_log.Warn(ctx).Err(errEnc).Str("cache_key", cacheKey).Msg("billing_resolved_price_cache_encode_failed")
		return
	}
	if err := repoRedis.SetResolvedPriceRaw(ctx, cacheKey, encoded, ttl); err != nil {
		numan_log.Warn(ctx).Err(err).Dep(numan_log.DepRedis).Str("cache_key", cacheKey).Msg("billing_resolved_price_cache_write_degraded")
	}
}
