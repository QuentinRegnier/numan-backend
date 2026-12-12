package redis_test

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	repoRedis "github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBillingRedisPrimitives(t *testing.T) {
	ctx := context.Background()

	t.Run("CollectionsInitializedAndRefreshStandardTTL", func(t *testing.T) {
		_ = test.SetupTestRedis(t)

		require.NotNil(t, repoRedis.BillingEntitlements)
		require.NotNil(t, repoRedis.BillingEntitlementVer)
		require.NotNil(t, repoRedis.BillingIngestNonces)
		assert.Equal(t, variables.VeryShortTTL, repoRedis.BillingEntitlements.DefaultTTL)
		assert.Equal(t, variables.StandardTTL, repoRedis.BillingEntitlementVer.DefaultTTL)
		assert.Equal(t, variables.VeryShortTTL, repoRedis.BillingIngestNonces.DefaultTTL)

		orig := variables.StandardTTL
		repoRedis.RefreshStandardTTL(48 * time.Hour)
		defer repoRedis.RefreshStandardTTL(orig)
		assert.Equal(t, 48*time.Hour, repoRedis.BillingEntitlementVer.DefaultTTL)
		assert.Equal(t, variables.VeryShortTTL, repoRedis.BillingEntitlements.DefaultTTL)
	})

	t.Run("VerifyAndClaimBillingNonce_Fresh_Replay_And_FailClosed503", func(t *testing.T) {
		_ = test.SetupTestRedis(t)

		ok, err := repoRedis.VerifyAndClaimBillingNonce(ctx, "kid1", "abcdef0123456789abcdef0123456789", 180*time.Second)
		require.NoError(t, err)
		assert.True(t, ok)

		// Replay must return false, nil
		okReplay, err := repoRedis.VerifyAndClaimBillingNonce(ctx, "kid1", "abcdef0123456789abcdef0123456789", 180*time.Second)
		require.NoError(t, err)
		assert.False(t, okReplay)

		// Different keyID with same nonce is distinct
		okOtherKid, err := repoRedis.VerifyAndClaimBillingNonce(ctx, "kid2", "abcdef0123456789abcdef0123456789", 180*time.Second)
		require.NoError(t, err)
		assert.True(t, okOtherKid)

		// Redis outage MUST fail-closed with HTTP 503
		restore := test.DisableTestRedis(t)
		defer restore()

		okDown, errDown := repoRedis.VerifyAndClaimBillingNonce(ctx, "kid1", "freshnonce0123456789012345678901", 180*time.Second)
		require.Error(t, errDown)
		assert.False(t, okDown)
		appErr, isApp := numan_error.AsAppError(errDown)
		require.True(t, isApp)
		assert.Equal(t, http.StatusServiceUnavailable, appErr.HTTPStatus)
		assert.Equal(t, numan_error.CodeCacheError, appErr.Code)
	})

	t.Run("EntitlementCAS_AntiResurrection_And_ClusterSafe", func(t *testing.T) {
		_ = test.SetupTestRedisCluster(t)
		const uid int64 = 4201

		// Initially version 0, cache miss
		raw, ver, found, err := repoRedis.GetBillingEntitlementRaw(ctx, uid)
		require.NoError(t, err)
		assert.Nil(t, raw)
		assert.Equal(t, int64(0), ver)
		assert.False(t, found)

		// CAS write at observed version 0 succeeds
		written, err := repoRedis.SetBillingEntitlementIfVersionCurrent(ctx, uid, 0, []byte("tier:plus:v0"))
		require.NoError(t, err)
		assert.True(t, written)

		// Read back hits L1
		raw, ver, found, err = repoRedis.GetBillingEntitlementRaw(ctx, uid)
		require.NoError(t, err)
		assert.True(t, found)
		assert.Equal(t, int64(0), ver)
		assert.Equal(t, []byte("tier:plus:v0"), raw)

		// Chargeback invalidation bumps version to 1 and deletes payload
		newVer, err := repoRedis.BumpAndInvalidateBillingEntitlement(ctx, uid)
		require.NoError(t, err)
		assert.Equal(t, int64(1), newVer)

		raw, ver, found, err = repoRedis.GetBillingEntitlementRaw(ctx, uid)
		require.NoError(t, err)
		assert.False(t, found)
		assert.Equal(t, int64(1), ver)
		assert.Nil(t, raw)

		// Stale reader attempting CAS write with observed version 0 MUST be rejected (anti-resurrection!)
		resurrected, err := repoRedis.SetBillingEntitlementIfVersionCurrent(ctx, uid, 0, []byte("stale:plus"))
		require.NoError(t, err)
		assert.False(t, resurrected)

		_, _, foundAfterStale, err := repoRedis.GetBillingEntitlementRaw(ctx, uid)
		require.NoError(t, err)
		assert.False(t, foundAfterStale)

		// BumpAndSet atomically advances to version 2 and writes fresh payload
		ver2, err := repoRedis.BumpAndSetBillingEntitlement(ctx, uid, func(v int64) ([]byte, error) {
			assert.Equal(t, int64(2), v)
			return []byte("tier:free:v2"), nil
		})
		require.NoError(t, err)
		assert.Equal(t, int64(2), ver2)

		raw2, curVer2, found2, err := repoRedis.GetBillingEntitlementRaw(ctx, uid)
		require.NoError(t, err)
		assert.True(t, found2)
		assert.Equal(t, int64(2), curVer2)
		assert.Equal(t, []byte("tier:free:v2"), raw2)
	})
}
