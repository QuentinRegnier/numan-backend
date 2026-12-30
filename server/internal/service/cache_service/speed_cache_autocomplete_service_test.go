package cache_service

import (
	"context"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAutocompleteTextL1_CacheService(t *testing.T) {
	t.Run("resolves_users_presence_and_communities_in_order", func(t *testing.T) {
		_ = test.SetupTestRedis(t)
		ctx := context.Background()

		require.NoError(t, UpdateUserLiteInSpeedCache(ctx, lite_models.UserLiteRequest{
			ID: 10, Username: "Alice_A", Grade: variables.UserGradeUser, TrustScore: 0.9,
		}))
		require.NoError(t, UpdateUserLiteInSpeedCache(ctx, lite_models.UserLiteRequest{
			ID: 11, Username: "alice_b", Grade: variables.UserGradeModerator, TrustScore: 0.95,
		}))
		require.NoError(t, MarkUserOnline(ctx, 11))

		require.NoError(t, StoreCommunityLiteInSpeedCache(ctx, lite_models.CommunityLiteRequest{
			ID: 20, Name: "Alice_Community", Description: "Desc", MemberCount: 15,
		}))

		// Case-insensitive query
		data := AutocompleteTextL1(ctx, "ALICE", 0, 10)
		require.NoError(t, data.UsersErr)
		require.NoError(t, data.CommErr)

		require.Len(t, data.Users, 2)
		assert.Equal(t, int64(10), data.Users[0].ID)
		assert.Equal(t, int64(11), data.Users[1].ID)
		assert.Equal(t, []bool{false, true}, data.UserOnline)

		require.Len(t, data.Communities, 1)
		assert.Equal(t, int64(20), data.Communities[0].ID)
		assert.Equal(t, "Alice_Community", data.Communities[0].Name)
	})

	t.Run("skips_corrupt_msgpack_without_breaking_presence_alignment", func(t *testing.T) {
		_ = test.SetupTestRedis(t)
		ctx := context.Background()

		require.NoError(t, UpdateUserLiteInSpeedCache(ctx, lite_models.UserLiteRequest{
			ID: 1, Username: "bob_1", Grade: variables.UserGradeUser, TrustScore: 0.9,
		}))
		// Corrupt entry in middle
		require.NoError(t, redis.UsersLex.ZAdd(ctx, variables.LexicographicGlobalKey, 0, "bob_2:2"))
		require.NoError(t, redis.UsersLite.SetPrimitive(ctx, int64(2), "\xff\xff\xff"))
		require.NoError(t, MarkUserOnline(ctx, 2))

		require.NoError(t, UpdateUserLiteInSpeedCache(ctx, lite_models.UserLiteRequest{
			ID: 3, Username: "bob_3", Grade: variables.UserGradeUser, TrustScore: 0.9,
		}))
		require.NoError(t, MarkUserOnline(ctx, 3))

		data := AutocompleteTextL1(ctx, "bob", 0, 10)
		require.NoError(t, data.UsersErr)
		require.Len(t, data.Users, 2)
		assert.Equal(t, int64(1), data.Users[0].ID)
		assert.Equal(t, int64(3), data.Users[1].ID)
		assert.Equal(t, []bool{false, true}, data.UserOnline)
	})
}
