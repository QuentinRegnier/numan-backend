package cache_service_test

import (
	"context"
	"database/sql/driver"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/billing_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/schemas"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	repoMongo "github.com/QuentinRegnier/numan-backend/server/internal/repository/mongo"
	repoRedis "github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo/integration/mtest"
)

func TestBillingEntitlementCachePipeline(t *testing.T) {
	ctx := context.Background()
	restoreClock := cache_service.SetBillingClockForTest(func() time.Time {
		return time.UnixMilli(1760000010000).UTC()
	})
	t.Cleanup(restoreClock)
	t.Cleanup(func() { _ = billing_models.SetSubscriptionGracePeriod(0) })

	t.Run("L3Hydration_Then_WarmL1Read_And_Invalidation", func(t *testing.T) {
		_ = test.SetupTestRedis(t)
		origMongo := repoMongo.BillingEntitlements
		repoMongo.BillingEntitlements = nil
		t.Cleanup(func() { repoMongo.BillingEntitlements = origMongo })

		var pgCalls atomic.Int32
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			pgCalls.Add(1)
			return test.NewMockRows(
				[]string{"user_id", "tier", "status", "valid_until_ms", "updated_at_ms"},
				[][]driver.Value{{int64(701), "plus", "active", int64(1765000000000), int64(1760000001000)}},
			), nil
		}, nil)

		// 1st read: L1 miss -> L3 Postgres hit -> promotes to L1
		view, err := cache_service.GetUserEntitlement(ctx, 701)
		require.NoError(t, err)
		assert.Equal(t, billing_models.TierPlus, view.Tier)
		assert.Equal(t, billing_models.SubStatusActive, view.Status)
		assert.Equal(t, int32(1), pgCalls.Load())

		// 2nd read: warm L1 Redis hit -> zero additional Postgres calls
		viewWarm, err := cache_service.GetUserEntitlement(ctx, 701)
		require.NoError(t, err)
		assert.Equal(t, billing_models.TierPlus, viewWarm.Tier)
		assert.Equal(t, int32(1), pgCalls.Load())

		// PublishEntitlementUpdate bumps version to 1 and updates L1 immediately
		ver, err := cache_service.PublishEntitlementUpdate(ctx, billing_models.EntitlementView{
			UserID:       701,
			Tier:         billing_models.TierPremium,
			Status:       billing_models.SubStatusActive,
			ValidUntilMs: 1770000000000,
			UpdatedAtMs:  1760000002000,
		})
		require.NoError(t, err)
		assert.Equal(t, int64(1), ver)

		viewUpdated, err := cache_service.GetUserEntitlement(ctx, 701)
		require.NoError(t, err)
		assert.Equal(t, billing_models.TierPremium, viewUpdated.Tier)
		assert.Equal(t, int64(1), viewUpdated.CacheVersion)
		assert.Equal(t, int32(1), pgCalls.Load())

		// InvalidateUserEntitlement bumps version to 2 and evicts L1 -> next read hits L3 again
		verInv, err := cache_service.InvalidateUserEntitlement(ctx, 701)
		require.NoError(t, err)
		assert.Equal(t, int64(2), verInv)

		viewReloaded, err := cache_service.GetUserEntitlement(ctx, 701)
		require.NoError(t, err)
		assert.Equal(t, billing_models.TierPlus, viewReloaded.Tier)
		assert.Equal(t, int64(2), viewReloaded.CacheVersion)
		assert.Equal(t, int32(2), pgCalls.Load())
	})

	t.Run("L2MongoFallback_PromotesToL1", func(t *testing.T) {
		_ = test.SetupTestRedis(t)
		origMongo := repoMongo.BillingEntitlements
		t.Cleanup(func() { repoMongo.BillingEntitlements = origMongo })

		var pgCalls atomic.Int32
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			pgCalls.Add(1)
			return test.NewMockRows(
				[]string{"user_id", "tier", "status", "valid_until_ms", "updated_at_ms"},
				[][]driver.Value{{int64(702), "free", "none", int64(0), int64(0)}},
			), nil
		}, nil)

		mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))
		mt.Run("reads from L2 Mongo on L1 miss", func(mt *mtest.T) {
			repoMongo.BillingEntitlements = test.NewMockCollection(mt, "billing.entitlements", schemas.BillingEntitlementsSchema)
			mt.AddMockResponses(mtest.CreateCursorResponse(
				0,
				mt.DB.Name()+".billing.entitlements",
				mtest.FirstBatch,
				bson.D{
					{Key: "id", Value: int64(702)},
					{Key: "tier", Value: billing_models.TierPlus},
					{Key: "status", Value: billing_models.SubStatusActive},
					{Key: "valid_until_ms", Value: int64(1769000000000)},
					{Key: "cache_version", Value: int64(0)},
					{Key: "updated_at_ms", Value: int64(1760000003000)},
				},
			))

			view, err := cache_service.GetUserEntitlement(ctx, 702)
			require.NoError(mt, err)
			assert.Equal(mt, billing_models.TierPlus, view.Tier)
			assert.Equal(mt, int32(0), pgCalls.Load(), "L2 Mongo hit must not query L3 Postgres")

			// Verify promoted to L1 Redis
			_, _, foundL1, errL1 := repoRedis.GetBillingEntitlementRaw(ctx, 702)
			require.NoError(mt, errL1)
			assert.True(mt, foundL1)
		})
	})

	t.Run("ConcurrentInvalidationRace_AntiResurrection", func(t *testing.T) {
		_ = test.SetupTestRedis(t)
		origMongo := repoMongo.BillingEntitlements
		repoMongo.BillingEntitlements = nil
		t.Cleanup(func() { repoMongo.BillingEntitlements = origMongo })

		var pgCallNum atomic.Int32
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			call := pgCallNum.Add(1)
			if call == 1 {
				// Simulate a chargeback invalidation firing AFTER reader observed version 0
				// and BEFORE reader finishes L3 Postgres query & attempts L1 CAS write!
				ver, invErr := cache_service.InvalidateUserEntitlement(ctx, 703)
				require.NoError(t, invErr)
				assert.Equal(t, int64(1), ver)

				// Return stale pre-chargeback snapshot from in-flight query
				return test.NewMockRows(
					[]string{"user_id", "tier", "status", "valid_until_ms", "updated_at_ms"},
					[][]driver.Value{{int64(703), "premium", "active", int64(1769000000000), int64(1760000001000)}},
				), nil
			}
			// Subsequent query sees authoritative revoked_chargeback / free state
			return test.NewMockRows(
				[]string{"user_id", "tier", "status", "valid_until_ms", "updated_at_ms"},
				[][]driver.Value{{int64(703), "free", "revoked_chargeback", int64(0), int64(1760000009000)}},
			), nil
		}, nil)

		// First read returns the in-flight snapshot, but CAS promotion to L1 MUST be skipped!
		_, err := cache_service.GetUserEntitlement(ctx, 703)
		require.NoError(t, err)

		// Verify L1 does NOT contain the stale premium payload
		_, curVer, foundL1, errL1 := repoRedis.GetBillingEntitlementRaw(ctx, 703)
		require.NoError(t, errL1)
		assert.False(t, foundL1, "stale L3 payload must NEVER be resurrected into L1 after version bump")
		assert.Equal(t, int64(1), curVer)

		// Next read fetches fresh authoritative free/revoked_chargeback from L3 and caches at version 1
		freshView, err := cache_service.GetUserEntitlement(ctx, 703)
		require.NoError(t, err)
		assert.Equal(t, billing_models.TierFree, freshView.Tier)
		assert.Equal(t, billing_models.SubStatusRevokedChargeback, freshView.Status)
		assert.Equal(t, int64(1), freshView.CacheVersion)
	})

	t.Run("RedisOutage_DegradesSafelyToL3Postgres", func(t *testing.T) {
		_ = test.SetupTestRedis(t)
		origMongo := repoMongo.BillingEntitlements
		repoMongo.BillingEntitlements = nil
		t.Cleanup(func() { repoMongo.BillingEntitlements = origMongo })

		restore := test.DisableTestRedis(t)
		defer restore()

		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return test.NewMockRows(
				[]string{"user_id", "tier", "status", "valid_until_ms", "updated_at_ms"},
				[][]driver.Value{{int64(704), "plus", "active", int64(1771000000000), int64(1760000004000)}},
			), nil
		}, nil)

		view, err := cache_service.GetUserEntitlement(ctx, 704)
		require.NoError(t, err)
		assert.Equal(t, billing_models.TierPlus, view.Tier)
		assert.Equal(t, billing_models.SubStatusActive, view.Status)

		// Publish & invalidate must also degrade safely without returning fatal error
		_, errPub := cache_service.PublishEntitlementUpdate(ctx, view)
		require.NoError(t, errPub)

		_, errInv := cache_service.InvalidateUserEntitlement(ctx, 704)
		require.NoError(t, errInv)
	})
}
