package cache_service

import (
	"context"
	"database/sql/driver"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBanEvasionCacheService_L1AndL3Rehydration(t *testing.T) {
	_ = test.SetupTestRedis(t)
	ctx := context.Background()

	t.Run("email_l1_hit", func(t *testing.T) {
		require.NoError(t, AddBannedEmailHash(ctx, "ehash-l1"))
		assert.True(t, IsEmailHashBannedCascade(ctx, "ehash-l1"))
		assert.False(t, IsEmailHashBannedCascade(ctx, ""))
	})

	t.Run("phone_l1_hit", func(t *testing.T) {
		require.NoError(t, AddBannedPhoneHash(ctx, "phash-l1"))
		assert.True(t, IsPhoneHashBannedCascade(ctx, "phash-l1"))
	})

	t.Run("email_l1_miss_falls_back_to_l3_and_rehydrates_l1", func(t *testing.T) {
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			assert.Contains(t, query, "moderation.func_is_identity_banned")
			return test.NewMockRows([]string{"func_is_identity_banned"}, [][]driver.Value{{true}}), nil
		}, nil)

		assert.True(t, IsEmailHashBannedCascade(ctx, "ehash-l3-only"))

		// Verify L1 was rehydrated
		isMember, err := redis.BanEvasionIdentityBlacklist.SIsMember(ctx, variables.BanEvasionSetEmail, "ehash-l3-only")
		require.NoError(t, err)
		assert.True(t, isMember)
	})

	t.Run("device_l1_miss_falls_back_to_l3_and_rehydrates_l1", func(t *testing.T) {
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			assert.Contains(t, query, "moderation.func_is_device_banned")
			return test.NewMockRows([]string{"func_is_device_banned"}, [][]driver.Value{{true}}), nil
		}, nil)

		assert.True(t, IsDeviceHashBannedCascade(ctx, variables.BannedDeviceTypeFirebase, "dev-l3-only"))

		isMember, err := redis.BanEvasionIdentityBlacklist.SIsMember(ctx, variables.BanEvasionSetDevice, "dev-l3-only")
		require.NoError(t, err)
		assert.True(t, isMember)

		require.NoError(t, RemoveBannedDeviceHashes(ctx, []postgres.BannedDeviceRef{
			{DeviceHash: "dev-l3-only", DeviceType: variables.BannedDeviceTypeFirebase},
		}))
		isMember, err = redis.BanEvasionIdentityBlacklist.SIsMember(ctx, variables.BanEvasionSetDevice, "dev-l3-only")
		require.NoError(t, err)
		assert.False(t, isMember)
	})

	t.Run("certification_l1_and_l3_rehydration_and_removal", func(t *testing.T) {
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			assert.Contains(t, query, "moderation.func_is_certification_banned")
			return test.NewMockRows([]string{"func_is_certification_banned"}, [][]driver.Value{{true}}), nil
		}, nil)

		assert.True(t, IsCertificationHashBannedCascade(ctx, "cert-l3"))
		require.NoError(t, RemoveBannedCertificationHashes(ctx, []string{"cert-l3"}))

		isMember, err := redis.BanEvasionIdentityBlacklist.SIsMember(ctx, variables.BanEvasionSetCert, "cert-l3")
		require.NoError(t, err)
		assert.False(t, isMember)
	})

	t.Run("recent_ban_subnet_and_velocity", func(t *testing.T) {
		assert.False(t, HasRecentBanOnSubnet(ctx, "198.51.100.0/24"))
		require.NoError(t, MarkRecentBanSubnet(ctx, "198.51.100.0/24", time.Hour))
		assert.True(t, HasRecentBanOnSubnet(ctx, "198.51.100.0/24"))

		c1, err := RecordAndCountSignupVelocity(ctx, "subnet:198.51.100.0/24", "u1", time.Hour)
		require.NoError(t, err)
		assert.Equal(t, int64(1), c1)

		c2, err := RecordAndCountSignupVelocity(ctx, "subnet:198.51.100.0/24", "u2", time.Hour)
		require.NoError(t, err)
		assert.Equal(t, int64(2), c2)

		riskRes := EvaluateSignupRiskRedis(ctx, "198.51.100.0/24", "ua-hash-1", "u3", time.Hour)
		require.NoError(t, riskRes.SubnetErr)
		require.NoError(t, riskRes.UAErr)
		assert.Equal(t, int64(3), riskRes.SubnetCount)
		assert.Equal(t, int64(1), riskRes.UACount)
		assert.True(t, riskRes.RecentBanSubnet)
	})

	t.Run("signup_cascade_combined_l3_rehydrates_banned_device", func(t *testing.T) {
		calls := 0
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			calls++
			assert.Contains(t, query, "moderation.func_is_identity_banned")
			assert.Contains(t, query, "moderation.func_is_device_banned")
			return test.NewMockRows(
				[]string{"identity_banned", "device_banned"},
				[][]driver.Value{{false, true}},
			), nil
		}, nil)

		sig, banned := CheckSignupBansCascade(ctx, "clean-e", "clean-p", variables.BannedDeviceTypeFirebase, "banned-dev-l3")
		assert.True(t, banned)
		assert.Equal(t, "firebase_installation_id", sig)
		assert.Equal(t, 1, calls)

		isMember, err := redis.BanEvasionIdentityBlacklist.SIsMember(ctx, variables.BanEvasionSetDevice, "banned-dev-l3")
		require.NoError(t, err)
		assert.True(t, isMember)
	})
}
