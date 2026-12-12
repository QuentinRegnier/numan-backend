package cache_service

import (
	"context"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/billing_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	repoRedis "github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/vmihailenco/msgpack/v5"
)

// GetCachedFXRate retrieves a short-lived FX rate record from Tier 1 Redis Core.
// Returns (nil, false) safely on miss, unmarshal corruption, or Redis outage (never blocks L3 fallback).
func GetCachedFXRate(ctx context.Context, provider, baseCurrency, quoteCurrency, dateKey string) (*billing_models.FXRateRecord, bool) {
	raw, found, err := repoRedis.GetBillingFXRateRaw(ctx, provider, baseCurrency, quoteCurrency, dateKey)
	if err != nil {
		numan_log.Warn(ctx).
			Err(err).
			Dep(numan_log.DepRedis).
			Str("provider", provider).
			Str("base_currency", baseCurrency).
			Str("quote_currency", quoteCurrency).
			Msg("billing_fx_cache_read_degraded")
		return nil, false
	}
	if !found || len(raw) == 0 {
		return nil, false
	}
	var rec billing_models.FXRateRecord
	if errUn := msgpack.Unmarshal(raw, &rec); errUn != nil {
		numan_log.Warn(ctx).
			Err(errUn).
			Dep(numan_log.DepRedis).
			Str("provider", provider).
			Msg("billing_fx_cache_corrupt_payload")
		return nil, false
	}
	if rec.RateMicros <= 0 || rec.EffectiveDate == "" {
		return nil, false
	}
	return &rec, true
}

// SetCachedFXRate caches an authoritative FX rate record in Tier 1 Redis Core for short-lived lookups.
// Errors are logged and swallowed so Redis degradation never breaks durable PostgreSQL/Frankfurter resolution.
func SetCachedFXRate(ctx context.Context, provider, baseCurrency, quoteCurrency, dateKey string, rec billing_models.FXRateRecord, ttl time.Duration) {
	if rec.RateMicros <= 0 || rec.EffectiveDate == "" {
		return
	}
	encoded, errEnc := msgpack.Marshal(rec)
	if errEnc != nil {
		numan_log.Warn(ctx).Err(errEnc).Str("provider", provider).Msg("billing_fx_cache_encode_failed")
		return
	}
	if err := repoRedis.SetBillingFXRateRaw(ctx, provider, baseCurrency, quoteCurrency, dateKey, encoded, ttl); err != nil {
		numan_log.Warn(ctx).
			Err(err).
			Dep(numan_log.DepRedis).
			Str("provider", provider).
			Str("base_currency", baseCurrency).
			Str("quote_currency", quoteCurrency).
			Msg("billing_fx_cache_write_degraded")
	}
}
