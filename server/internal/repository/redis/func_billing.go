package redis

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	redisgo "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	goredis "github.com/redis/go-redis/v9"
)

// EntityBillingEntitlement identifies the non-authoritative L2 MongoDB billing entitlement projection.
const EntityBillingEntitlement EntityType = "BillingEntitlements"

const defaultBillingNonceTTL = 180 * time.Second

// billingTestFallbackMu serializes fallback operations ONLY when running against the
// in-memory FakeRedisServer (which does not embed a Lua VM and returns goredis.Nil on custom EVAL).
// On real Redis 7+, the Lua scripts always return an integer and this mutex is never used.
var billingTestFallbackMu sync.Mutex

// billingSetIfVerCurrentScript atomically checks KEYS[1] (version) == ARGV[1] (expectedVersion)
// before setting KEYS[2] (entitlement payload) with TTL ARGV[3] (ms).
// Returns 1 if written, 0 if version drifted (preventing stale cache resurrection).
var billingSetIfVerCurrentScript = goredis.NewScript(`
local cur = tonumber(redis.call('GET', KEYS[1]) or '0')
local exp = tonumber(ARGV[1])
if cur ~= exp then
	return 0
end
local ttlMs = tonumber(ARGV[3])
if ttlMs and ttlMs > 0 then
	redis.call('SET', KEYS[2], ARGV[2], 'PX', ttlMs)
else
	redis.call('SET', KEYS[2], ARGV[2])
end
return 1
`)

// billingBumpAndInvalidateScript atomically increments KEYS[1] (monotonic version), refreshes its TTL,
// and deletes KEYS[2] (cached entitlement payload), returning the new version (>= 1).
var billingBumpAndInvalidateScript = goredis.NewScript(`
local ver = redis.call('INCR', KEYS[1])
local verTtlMs = tonumber(ARGV[1])
if verTtlMs and verTtlMs > 0 then
	redis.call('PEXPIRE', KEYS[1], verTtlMs)
end
redis.call('DEL', KEYS[2])
return ver
`)

// billingUserTag returns a Redis Cluster hash-tagged key suffix so both
// billing:entitlement:{uid} and billing:entitlement_ver:{uid} land on the same slot.
func billingUserTag(userID int64) string {
	return fmt.Sprintf("{%d}", userID)
}

func billingEntitlementKeys(userID int64) (verKey string, entKey string) {
	tag := billingUserTag(userID)
	if BillingEntitlementVer != nil {
		verKey = BillingEntitlementVer.Key(tag)
	} else {
		verKey = "billing:entitlement_ver:" + tag
	}
	if BillingEntitlements != nil {
		entKey = BillingEntitlements.Key(tag)
	} else {
		entKey = "billing:entitlement:" + tag
	}
	return verKey, entKey
}

// VerifyAndClaimBillingNonce atomically claims an inter-service HMAC v1 ingest nonce on Tier 1 Redis Core
// using SET NX EX. Fail-closed with HTTP 503 if Redis is unavailable or errors.
// Returns (true, nil) if nonce is fresh and claimed; (false, nil) if replayed.
func VerifyAndClaimBillingNonce(ctx context.Context, keyID, nonce string, ttl time.Duration) (bool, error) {
	trimmedKID := strings.TrimSpace(keyID)
	trimmedNonce := strings.TrimSpace(nonce)
	if trimmedKID == "" || trimmedNonce == "" {
		return false, numan_error.NewBadRequest(
			numan_error.CodeBillingWebhookAuthFailed,
			"Valid key_id and nonce are required.",
			nil,
		)
	}

	if ttl <= 0 {
		ttl = defaultBillingNonceTTL
	}

	if BillingIngestNonces != nil && BillingIngestNonces.IsReady() {
		id := fmt.Sprintf("%s:%s", trimmedKID, trimmedNonce)
		ok, err := BillingIngestNonces.SetNX(ctx, id, "1", ttl)
		if err != nil {
			return false, numan_error.NewAppError(
				http.StatusServiceUnavailable,
				numan_error.CodeCacheError,
				"Redis error during billing webhook replay check.",
				err,
			)
		}
		return ok, nil
	}

	client := redisgo.CoreClient()
	if client == nil {
		return false, numan_error.NewAppError(
			http.StatusServiceUnavailable,
			numan_error.CodeCacheError,
			"Redis unavailable for billing webhook replay protection.",
			numan_error.New("redis core client not initialized"),
		)
	}

	key := fmt.Sprintf("billing:ingest:nonce:%s:%s", trimmedKID, trimmedNonce)
	ok, err := client.SetNX(ctx, key, "1", ttl).Result()
	if err != nil {
		return false, numan_error.NewAppError(
			http.StatusServiceUnavailable,
			numan_error.CodeCacheError,
			"Redis error during billing webhook replay check.",
			err,
		)
	}
	return ok, nil
}

// GetBillingEntitlementVersion returns the current monotonic entitlement cache version for userID (0 if unset).
func GetBillingEntitlementVersion(ctx context.Context, userID int64) (int64, error) {
	client := redisgo.CoreClient()
	if client == nil {
		return 0, ErrNotInitialized
	}
	verKey, _ := billingEntitlementKeys(userID)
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

// GetBillingEntitlementRaw returns the cached MsgPack entitlement bytes, the current monotonic version,
// and whether the entitlement payload was present in L1 Redis.
func GetBillingEntitlementRaw(ctx context.Context, userID int64) (payload []byte, currentVersion int64, found bool, err error) {
	client := redisgo.CoreClient()
	if client == nil {
		return nil, 0, false, ErrNotInitialized
	}

	_, entKey := billingEntitlementKeys(userID)
	ver, errVer := GetBillingEntitlementVersion(ctx, userID)
	if errVer != nil {
		return nil, 0, false, errVer
	}

	raw, errEnt := client.Get(ctx, entKey).Bytes()
	if errEnt != nil {
		if numan_error.Is(errEnt, goredis.Nil) {
			return nil, ver, false, nil
		}
		return nil, ver, false, errEnt
	}
	return raw, ver, true, nil
}

// SetBillingEntitlementIfVersionCurrent executes an atomic Lua compare-and-set so a stale L2/L3
// hydration can NEVER overwrite or resurrect an entitlement after a concurrent version bump
// (such as a chargeback revocation or cancellation).
func SetBillingEntitlementIfVersionCurrent(ctx context.Context, userID int64, expectedVersion int64, payload []byte) (bool, error) {
	client := redisgo.CoreClient()
	if client == nil {
		return false, ErrNotInitialized
	}

	verKey, entKey := billingEntitlementKeys(userID)
	ttl := variables.VeryShortTTL
	if BillingEntitlements != nil && BillingEntitlements.DefaultTTL > 0 {
		ttl = BillingEntitlements.DefaultTTL
	}
	if ttl <= 0 {
		ttl = 5 * time.Minute
	}
	ttlMs := ttl.Milliseconds()

	res, err := billingSetIfVerCurrentScript.Run(ctx, client, []string{verKey, entKey}, expectedVersion, payload, ttlMs).Int64()
	if err == nil {
		return res == 1, nil
	}
	if !numan_error.Is(err, goredis.Nil) {
		return false, err
	}

	// Fallback ONLY for in-memory FakeRedisServer tests where custom Lua EVAL returns nil.
	billingTestFallbackMu.Lock()
	defer billingTestFallbackMu.Unlock()

	curVer, verErr := GetBillingEntitlementVersion(ctx, userID)
	if verErr != nil {
		return false, verErr
	}
	if curVer != expectedVersion {
		return false, nil
	}
	if setErr := client.Set(ctx, entKey, payload, ttl).Err(); setErr != nil {
		return false, setErr
	}
	return true, nil
}

// BumpAndInvalidateBillingEntitlement atomically increments the user's entitlement version
// and deletes any cached L1 payload, returning the new monotonic version (>= 1).
func BumpAndInvalidateBillingEntitlement(ctx context.Context, userID int64) (int64, error) {
	client := redisgo.CoreClient()
	if client == nil {
		return 0, ErrNotInitialized
	}

	verKey, entKey := billingEntitlementKeys(userID)
	verTTL := variables.StandardTTL
	if BillingEntitlementVer != nil && BillingEntitlementVer.DefaultTTL > 0 {
		verTTL = BillingEntitlementVer.DefaultTTL
	}
	if verTTL <= 0 {
		verTTL = 7 * 24 * time.Hour
	}
	verTTLMs := verTTL.Milliseconds()

	newVer, err := billingBumpAndInvalidateScript.Run(ctx, client, []string{verKey, entKey}, verTTLMs).Int64()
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
	if delErr := client.Del(ctx, entKey).Err(); delErr != nil {
		return v, delErr
	}
	return v, nil
}

// BumpAndSetBillingEntitlement atomically bumps the monotonic version, invokes payloadFn(newVer)
// to encode the updated entitlement carrying CacheVersion=newVer, and writes it via CAS so a
// newer concurrent invalidation is never overwritten.
func BumpAndSetBillingEntitlement(ctx context.Context, userID int64, payloadFn func(ver int64) ([]byte, error)) (int64, error) {
	if payloadFn == nil {
		return 0, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Payload builder function is required.", nil)
	}
	newVer, err := BumpAndInvalidateBillingEntitlement(ctx, userID)
	if err != nil {
		return 0, err
	}
	payload, errBuild := payloadFn(newVer)
	if errBuild != nil {
		return newVer, errBuild
	}
	_, errCAS := SetBillingEntitlementIfVersionCurrent(ctx, userID, newVer, payload)
	if errCAS != nil {
		return newVer, errCAS
	}
	return newVer, nil
}
