package redis

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	redisgo "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	goredis "github.com/redis/go-redis/v9"
)

// billingPriceTag wraps priceID in a Redis Cluster hash tag so billing:price:{uuid}
// and billing:price_ver:{uuid} always map to the same slot (zero CROSSSLOT Lua errors).
func billingPriceTag(priceID string) string {
	return "{" + strings.ToLower(strings.TrimSpace(priceID)) + "}"
}

func billingPriceKeys(priceID string) (verKey string, objKey string) {
	tag := billingPriceTag(priceID)
	if BillingPriceVer != nil {
		verKey = BillingPriceVer.Key(tag)
	} else {
		verKey = "billing:price_ver:" + tag
	}
	if BillingPrices != nil {
		objKey = BillingPrices.Key(tag)
	} else {
		objKey = "billing:price:" + tag
	}
	return verKey, objKey
}

// BuildResolvedPriceCacheKey constructs a collision-free Redis key incorporating:
//   - price UUID
//   - price record version (invalidated automatically when price is updated/deactivated)
//   - currency (EUR, GBP, CHF)
//   - pricing mode ("manual" | "auto_convert")
//   - FX observation date & exact FX rate micros (invalidated automatically when FX rate changes)
//   - commercial margin bps
//   - commercial rounding policy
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
	id := strings.ToLower(strings.TrimSpace(priceID))
	cur := strings.ToUpper(strings.TrimSpace(currency))
	mode := strings.ToLower(strings.TrimSpace(pricingMode))
	d := strings.TrimSpace(fxDate)
	if d == "" {
		d = "none"
	}
	rp := strings.ToLower(strings.TrimSpace(roundingPolicy))
	if rp == "" {
		rp = "half_up"
	}
	suffix := fmt.Sprintf("%s:v%d:%s:%s:%s:%d:m%d:%s", id, priceVersion, cur, mode, d, fxRateMicros, marginBps, rp)
	if BillingPriceResolved != nil {
		return BillingPriceResolved.Key(suffix)
	}
	return "billing:price:resolved:" + suffix
}

// GetBillingPriceVersion returns the current monotonic invalidation version for priceID (0 if unset).
func GetBillingPriceVersion(ctx context.Context, priceID string) (int64, error) {
	client := redisgo.CoreClient()
	if client == nil {
		return 0, ErrNotInitialized
	}
	verKey, _ := billingPriceKeys(priceID)
	raw, err := client.Get(ctx, verKey).Result()
	if err != nil {
		if numan_error.Is(err, goredis.Nil) {
			return 0, nil
		}
		return 0, err
	}
	ver, parseErr := strconv.ParseInt(raw, 10, 64)
	if parseErr != nil {
		return 0, parseErr
	}
	return ver, nil
}

// GetBillingPriceRaw fetches a cached MsgPack PriceRecord and its current monotonic invalidation version.
func GetBillingPriceRaw(ctx context.Context, priceID string) (payload []byte, currentVersion int64, found bool, err error) {
	client := redisgo.CoreClient()
	if client == nil {
		return nil, 0, false, ErrNotInitialized
	}
	_, objKey := billingPriceKeys(priceID)
	ver, errVer := GetBillingPriceVersion(ctx, priceID)
	if errVer != nil {
		return nil, 0, false, errVer
	}
	raw, errObj := client.Get(ctx, objKey).Bytes()
	if errObj != nil {
		if numan_error.Is(errObj, goredis.Nil) {
			return nil, ver, false, nil
		}
		return nil, ver, false, errObj
	}
	return raw, ver, true, nil
}

// SetBillingPriceIfVersionCurrent performs an atomic CAS write using the existing Lua script pattern
// so a concurrent admin update/deactivation invalidation can never be overwritten by a stale read.
func SetBillingPriceIfVersionCurrent(ctx context.Context, priceID string, expectedVersion int64, payload []byte) (bool, error) {
	client := redisgo.CoreClient()
	if client == nil {
		return false, ErrNotInitialized
	}
	verKey, objKey := billingPriceKeys(priceID)
	ttl := variables.MinuteTTL
	if BillingPrices != nil && BillingPrices.DefaultTTL > 0 {
		ttl = BillingPrices.DefaultTTL
	}
	if ttl <= 0 {
		ttl = time.Minute
	}
	ttlMs := ttl.Milliseconds()

	res, err := billingSetIfVerCurrentScript.Run(ctx, client, []string{verKey, objKey}, expectedVersion, payload, ttlMs).Int64()
	if err == nil {
		return res == 1, nil
	}
	if !numan_error.Is(err, goredis.Nil) {
		return false, err
	}

	// Fallback ONLY for in-memory FakeRedisServer tests where custom Lua EVAL returns nil.
	billingTestFallbackMu.Lock()
	defer billingTestFallbackMu.Unlock()

	curVer, verErr := GetBillingPriceVersion(ctx, priceID)
	if verErr != nil {
		return false, verErr
	}
	if curVer != expectedVersion {
		return false, nil
	}
	if setErr := client.Set(ctx, objKey, payload, ttl).Err(); setErr != nil {
		return false, setErr
	}
	return true, nil
}

// BumpAndInvalidateBillingPrice atomically increments billing:price_ver:{uuid} and deletes billing:price:{uuid}.
func BumpAndInvalidateBillingPrice(ctx context.Context, priceID string) (int64, error) {
	client := redisgo.CoreClient()
	if client == nil {
		return 0, ErrNotInitialized
	}
	verKey, objKey := billingPriceKeys(priceID)
	verTTL := variables.StandardTTL
	if BillingPriceVer != nil && BillingPriceVer.DefaultTTL > 0 {
		verTTL = BillingPriceVer.DefaultTTL
	}
	if verTTL <= 0 {
		verTTL = 7 * 24 * time.Hour
	}
	verTTLMs := verTTL.Milliseconds()

	newVer, err := billingBumpAndInvalidateScript.Run(ctx, client, []string{verKey, objKey}, verTTLMs).Int64()
	if err == nil {
		return newVer, nil
	}
	if !numan_error.Is(err, goredis.Nil) {
		return 0, err
	}

	// Fallback ONLY for in-memory FakeRedisServer tests where custom Lua EVAL returns nil.
	billingTestFallbackMu.Lock()
	defer billingTestFallbackMu.Unlock()

	v, incrErr := client.Incr(ctx, verKey).Result()
	if incrErr != nil {
		return 0, incrErr
	}
	if verTTL > 0 {
		_ = client.Expire(ctx, verKey, verTTL).Err()
	}
	if delErr := client.Del(ctx, objKey).Err(); delErr != nil {
		return v, delErr
	}
	return v, nil
}

// GetResolvedPriceRaw reads a currency-specific resolved commercial price from Redis.
func GetResolvedPriceRaw(ctx context.Context, cacheKey string) ([]byte, bool, error) {
	client := redisgo.CoreClient()
	if client == nil {
		return nil, false, ErrNotInitialized
	}
	raw, err := client.Get(ctx, cacheKey).Bytes()
	if err != nil {
		if numan_error.Is(err, goredis.Nil) {
			return nil, false, nil
		}
		return nil, false, err
	}
	return raw, true, nil
}

// SetResolvedPriceRaw writes a currency-specific resolved commercial price to Redis with short-lived TTL.
func SetResolvedPriceRaw(ctx context.Context, cacheKey string, payload []byte, ttl time.Duration) error {
	client := redisgo.CoreClient()
	if client == nil {
		return ErrNotInitialized
	}
	if ttl <= 0 {
		if BillingPriceResolved != nil && BillingPriceResolved.DefaultTTL > 0 {
			ttl = BillingPriceResolved.DefaultTTL
		} else if variables.MinuteTTL > 0 {
			ttl = variables.MinuteTTL
		} else {
			ttl = time.Minute
		}
	}
	return client.Set(ctx, cacheKey, payload, ttl).Err()
}

// PublishBillingPriceSync broadcasts a Claim-Check Pub/Sub invalidation notification across API replicas
// reusing the existing Tier 3 Pub/Sub infrastructure (identical pattern to DynamicVariablesSync).
func PublishBillingPriceSync(ctx context.Context, payload []byte) error {
	if BillingPriceSync == nil {
		return ErrNotInitialized
	}
	return BillingPriceSync.PushFlux(ctx, payload)
}

// SubscribeBillingPriceSync subscribes to cross-replica price catalog invalidation events.
func SubscribeBillingPriceSync(ctx context.Context) (<-chan []byte, context.CancelFunc) {
	if BillingPriceSync == nil {
		ch := make(chan []byte)
		close(ch)
		return ch, func() {}
	}
	return BillingPriceSync.SubscribeFlux(ctx)
}
