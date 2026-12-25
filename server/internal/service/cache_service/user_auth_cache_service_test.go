package cache_service

import (
	"context"
	"database/sql/driver"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/auth_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	repoMongo "github.com/QuentinRegnier/numan-backend/server/internal/repository/mongo"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestUserAuthCacheService(t *testing.T) {
	ctx := context.Background()

	t.Run("SetUserAuthInCache -> L1 hit without hitting L2/L3", func(t *testing.T) {
		_ = test.SetupTestRedis(t)
		restoreMongo := test.ResetCollections()
		defer restoreMongo()
		repoMongo.Users = nil

		want := auth_models.UserPayload{
			ID:               42,
			Username:         "alice",
			Email:            "alice@numan.app",
			PasswordHash:     "hashed-secret",
			TwoFactorEnabled: true,
			TwoFactorMethod:  2,
			TOTPSecret:       "JBSWY3DPEHPK3PXP",
		}
		require.NoError(t, SetUserAuthInCache(ctx, want))

		// Verify TTL is NoTTL (-1 in Redis)
		ttl, errTTL := redis.UsersAuth.TTL(ctx, int64(42))
		require.NoError(t, errTTL)
		assert.Equal(t, int64(-1), int64(ttl))

		got, err := GetUserAuthCascade(ctx, 42)
		require.NoError(t, err)
		assert.Equal(t, want.ID, got.ID)
		assert.Equal(t, want.Username, got.Username)
		assert.Equal(t, want.PasswordHash, got.PasswordHash)
		assert.Equal(t, want.TOTPSecret, got.TOTPSecret)
	})

	t.Run("L1/L2 miss -> L3 Postgres fallback hydrates L1 and enqueues L2 heal", func(t *testing.T) {
		_ = test.SetupTestRedis(t)
		restoreMongo := test.ResetCollections()
		defer restoreMongo()
		repoMongo.Users = nil

		now := domain.NowTime().UTC()
		pgCalls := 0
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			pgCalls++
			return test.NewMockRows(
				[]string{
					"id", "username", "email", "email_verified", "phone", "phone_verified",
					"password_hash", "first_name", "last_name", "birthdate", "sex", "bio",
					"profile_picture_id", "grade", "location", "school", "work", "badges",
					"desactivated", "banned", "ban_reason", "ban_expires_at", "created_at", "updated_at",
					"two_factor_enabled", "two_factor_method", "totp_secret", "trust_score", "last_infraction_at",
				},
				[][]driver.Value{{
					int64(77), "bob", "bob@numan.app", true, "+33600000000", true,
					"pw-hash-77", "Bob", "Martin", "2000-01-01T00:00:00Z", 1, "Bio",
					nil, 0, "Lyon", nil, nil, "{}",
					false, false, nil, nil, now, now,
					true, 1, nil, 0.9, int64(0),
				}},
			), nil
		}, nil)

		// First call hits L3 and hydrates L1
		got1, err := GetUserAuthCascade(ctx, 77)
		require.NoError(t, err)
		assert.Equal(t, int64(77), got1.ID)
		assert.Equal(t, "bob", got1.Username)
		assert.Equal(t, 1, pgCalls)

		// Second call MUST hit L1 (no second Postgres call)
		got2, err := GetUserAuthCascade(ctx, 77)
		require.NoError(t, err)
		assert.Equal(t, int64(77), got2.ID)
		assert.Equal(t, 1, pgCalls)

		// Invalidate forces next call to fall back again
		require.NoError(t, InvalidateUserAuthCache(ctx, 77))
		_, err = GetUserAuthCascade(ctx, 77)
		require.NoError(t, err)
		assert.Equal(t, 2, pgCalls)
	})

	t.Run("NotFound when missing across all tiers", func(t *testing.T) {
		_ = test.SetupTestRedis(t)
		restoreMongo := test.ResetCollections()
		defer restoreMongo()
		repoMongo.Users = nil

		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return test.NewMockRows([]string{"id"}, nil), nil
		}, nil)

		_, err := GetUserAuthCascade(ctx, 999)
		var appErr *numan_error.AppError
		require.ErrorAs(t, err, &appErr)
		assert.Equal(t, numan_error.CodeNotFound, appErr.Code)
	})

	t.Run("Invalid userID rejected", func(t *testing.T) {
		_, err := GetUserAuthCascade(ctx, 0)
		var appErr *numan_error.AppError
		require.ErrorAs(t, err, &appErr)
		assert.Equal(t, numan_error.CodeInvalidPayload, appErr.Code)

		errSet := SetUserAuthInCache(ctx, auth_models.UserPayload{ID: 0})
		require.ErrorAs(t, errSet, &appErr)
		assert.Equal(t, numan_error.CodeInvalidPayload, appErr.Code)
	})
}
