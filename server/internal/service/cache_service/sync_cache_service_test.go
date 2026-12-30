package cache_service

import (
	"context"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSyncCacheService(t *testing.T) {
	ctx := context.Background()

	t.Run("RecordConversationMutation, RecordConversationMutationForConversation, RecordMessageMutation, and Pull Getters", func(t *testing.T) {
		srv := test.SetupTestRedis(t)

		require.NoError(t, RecordConversationMutation(ctx, 100, []int64{1, 2}))
		require.NoError(t, RecordMessageMutation(ctx, 100, 999, []int64{1, 2}))

		require.NoError(t, redis.ConvParticipants.SAdd(ctx, int64(101), int64(1), int64(2)))
		require.NoError(t, RecordConversationMutationForConversation(ctx, 101, 3))

		convIDs, err := GetModifiedConversationIDs(ctx, 1, 0)
		require.NoError(t, err)
		assert.ElementsMatch(t, []int64{100, 101}, convIDs)

		extraConvIDs, err := GetModifiedConversationIDs(ctx, 3, 0)
		require.NoError(t, err)
		assert.Equal(t, []int64{101}, extraConvIDs)

		msgIDs, err := GetModifiedMessageIDs(ctx, 100, 0)
		require.NoError(t, err)
		assert.Equal(t, []int64{999}, msgIDs)

		// RefreshTTL warning branch in RecordMessageMutation
		srv.SetFailCmd("EXPIRE", numan_error.New("expire warn"))
		require.NoError(t, RecordMessageMutation(ctx, 100, 1000, nil))
		srv.SetFailCmd("EXPIRE", nil)
	})

	t.Run("Error Paths", func(t *testing.T) {
		srv := test.SetupTestRedis(t)
		var appErr *numan_error.AppError

		srv.SetFailCmd("ZADD", numan_error.New("zadd err"))
		require.ErrorAs(t, RecordConversationMutation(ctx, 100, []int64{1}), &appErr)
		assert.Equal(t, numan_error.CodeCacheError, appErr.Code)

		require.ErrorAs(t, RecordMessageMutation(ctx, 100, 999, []int64{1}), &appErr)
		assert.Equal(t, numan_error.CodeCacheError, appErr.Code)
		srv.SetFailCmd("ZADD", nil)

		srv.SetFailCmd("ZRANGEBYSCORE", numan_error.New("zrangebyscore err"))
		_, err := GetModifiedConversationIDs(ctx, 1, 0)
		require.ErrorAs(t, err, &appErr)
		assert.Equal(t, numan_error.CodeCacheError, appErr.Code)

		_, err = GetModifiedMessageIDs(ctx, 100, 0)
		require.ErrorAs(t, err, &appErr)
		assert.Equal(t, numan_error.CodeCacheError, appErr.Code)
	})
}
