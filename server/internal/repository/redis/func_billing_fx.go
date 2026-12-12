package redis

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	redisgo "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/redis"
	goredis "github.com/redis/go-redis/v9"
)

// BuildBillingFXCacheKey constructs a collision-free Redis key scoped by provider, currency pair,
// and requested date so blended commercial rates and official provider-specific (e.g. ECB) rates
// NEVER collide or substitute for one another.
func BuildBillingFXCacheKey(provider, baseCurrency, quoteCurrency, dateKey string) string {
	prov := strings.ToLower(strings.TrimSpace(provider))
	base := strings.ToUpper(strings.TrimSpace(baseCurrency))
	quote := strings.ToUpper(strings.TrimSpace(quoteCurrency))
	d := strings.TrimSpace(dateKey)
	if d == "" {
		d = "latest"
	}
	suffix := fmt.Sprintf("%s:%s:%s:%s", prov, base, quote, d)
	if BillingFXRates != nil {
		return BillingFXRates.Key(suffix)
	}
	return "billing:fx:" + suffix
}

// GetBillingFXRateRaw fetches a short-lived cached MsgPack FX rate from Tier 1 Redis Core.
// Returns (nil, false, nil) on cache miss; returns error if Redis is unavailable or fails.
func GetBillingFXRateRaw(ctx context.Context, provider, baseCurrency, quoteCurrency, dateKey string) ([]byte, bool, error) {
	client := redisgo.CoreClient()
	if client == nil {
		return nil, false, ErrNotInitialized
	}
	key := BuildBillingFXCacheKey(provider, baseCurrency, quoteCurrency, dateKey)
	raw, err := client.Get(ctx, key).Bytes()
	if err != nil {
		if numan_error.Is(err, goredis.Nil) {
			return nil, false, nil
		}
		return nil, false, err
	}
	return raw, true, nil
}

// SetBillingFXRateRaw stores a short-lived MsgPack FX rate in Tier 1 Redis Core with explicit TTL.
func SetBillingFXRateRaw(ctx context.Context, provider, baseCurrency, quoteCurrency, dateKey string, payload []byte, ttl time.Duration) error {
	client := redisgo.CoreClient()
	if client == nil {
		return ErrNotInitialized
	}
	if ttl <= 0 {
		if BillingFXRates != nil && BillingFXRates.DefaultTTL > 0 {
			ttl = BillingFXRates.DefaultTTL
		} else {
			ttl = 5 * time.Minute
		}
	}
	key := BuildBillingFXCacheKey(provider, baseCurrency, quoteCurrency, dateKey)
	return client.Set(ctx, key, payload, ttl).Err()
}
