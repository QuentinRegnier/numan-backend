package redis_test

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSuggestPipelineHelpers(t *testing.T) {
	ctx := context.Background()

	t.Run("BatchHSetRelationsForTarget writes multiple fields in 1 HSET", func(t *testing.T) {
		_ = test.SetupTestRedis(t)

		err := redis.BatchHSetRelationsForTarget(ctx, 1001, map[int64]int{
			2001: variables.RelationStateFriend,
			2002: variables.RelationStateBlocked,
			2003: variables.RelationStateNone,
		})
		require.NoError(t, err)

		v1, err := redis.SpeedRelations.HGet(ctx, int64(1001), "2001")
		require.NoError(t, err)
		assert.Equal(t, "2", v1)

		v2, err := redis.SpeedRelations.HGet(ctx, int64(1001), "2002")
		require.NoError(t, err)
		assert.Equal(t, "-1", v2)

		v3, err := redis.SpeedRelations.HGet(ctx, int64(1001), "2003")
		require.NoError(t, err)
		assert.Equal(t, "0", v3)
	})

	t.Run("ZAddManyMembersWithTTL writes members and TTL in 1 pipeline", func(t *testing.T) {
		_ = test.SetupTestRedis(t)

		err := redis.SpeedAddable.ZAddManyMembersWithTTL(ctx, int64(42), 0, []string{"0_alice_10", "1_bob_20"}, 5*time.Minute)
		require.NoError(t, err)

		members, err := redis.ZRange(ctx, redis.SpeedAddable.Key(int64(42)), 0, -1)
		require.NoError(t, err)
		assert.Equal(t, []string{"0_alice_10", "1_bob_20"}, members)
	})

	t.Run("GetUsersLiteAndRelationsFromCallerL1 reads both in 1 pipeline", func(t *testing.T) {
		_ = test.SetupTestRedis(t)

		u1 := lite_models.UserLiteRequest{ID: 10, Username: "alice"}
		u2 := lite_models.UserLiteRequest{ID: 20, Username: "bob"}
		require.NoError(t, redis.UsersLite.SetObjectInt64(ctx, u1.ID, u1))
		require.NoError(t, redis.UsersLite.SetObjectInt64(ctx, u2.ID, u2))
		require.NoError(t, redis.BatchHSetRelationsForTarget(ctx, 1, map[int64]int{10: 2}))

		res := redis.GetUsersLiteAndRelationsFromCallerL1(ctx, 1, []int64{10, 20, 30})
		require.NoError(t, res.UsersErr)
		require.NoError(t, res.RelationsErr)
		assert.Equal(t, []bool{true, true, false}, res.UsersFound)
		assert.Equal(t, []bool{true, false, false}, res.RelationsFound)
		assert.Equal(t, "2", res.RelationsRaw[0])

		var decoded lite_models.UserLiteRequest
		require.NoError(t, redis.UnmarshalMsgPackString(res.UsersRaw[0], &decoded))
		assert.Equal(t, "alice", decoded.Username)
	})

	t.Run("SuggestPhase1CorePipeline and SuggestPhase2CorePipeline", func(t *testing.T) {
		_ = test.SetupTestRedis(t)

		callerID := int64(100)
		require.NoError(t, redis.UserInbox.ZAdd(ctx, callerID, 10, "5001"))
		require.NoError(t, redis.UserInbox.ZAdd(ctx, callerID, 20, "5002"))
		require.NoError(t, redis.ConvMeta.SetObject(ctx, int64(5001), lite_models.ConvLiteRequest{ID: 5001, Type: variables.ConversationTypeDirect}))

		require.NoError(t, redis.UsersLex.ZAdd(ctx, variables.LexicographicGlobalKey, 0, "alice:201"))
		require.NoError(t, redis.UsersLex.ZAdd(ctx, variables.LexicographicGlobalKey, 0, "albert:202"))
		require.NoError(t, redis.UsersLite.SetObjectInt64(ctx, 201, lite_models.UserLiteRequest{ID: 201, Username: "alice"}))
		require.NoError(t, redis.UsersLite.SetObjectInt64(ctx, 202, lite_models.UserLiteRequest{ID: 202, Username: "albert"}))
		require.NoError(t, redis.SpeedRelations.HSet(ctx, callerID, strconv.FormatInt(201, 10), 2))

		p1 := redis.SuggestPhase1CorePipeline(ctx, true, callerID, false, 0, variables.LexicographicGlobalKey, "al", 0, 10)
		require.NoError(t, p1.InboxErr)
		require.NoError(t, p1.LexErr)
		assert.Equal(t, []string{"5002", "5001"}, p1.InboxConvIDs)
		assert.Equal(t, []string{"albert:202", "alice:201"}, p1.LexEntries)

		p2 := redis.SuggestPhase2CorePipeline(ctx, callerID, p1.InboxConvIDs, []int64{202, 201})
		require.NoError(t, p2.ConvMetaErr)
		require.NoError(t, p2.UsersErr)
		require.NoError(t, p2.RelationsErr)
		assert.Equal(t, []bool{false, true}, p2.ConvMetaFound)
		assert.Equal(t, []bool{true, true}, p2.UsersFound)
		assert.Equal(t, []bool{false, true}, p2.RelationsFound)
		assert.Equal(t, "2", p2.RelationsRaw[1])
	})
}
