package realtime_service_test

import (
	"context"
	"net/http"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/conversation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/realtime_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDistributeToUsers(t *testing.T) {
	mr := test.SetupTestRedis(t)
	ctx := context.Background()

	t.Run("no-op when targetUserIDs is empty", func(t *testing.T) {
		err := realtime_service.DistributeToUsers(ctx, "test.event", map[string]string{"k": "v"}, nil)
		require.NoError(t, err)
	})

	t.Run("returns CodeInvalidPayload on unmarshalable payload", func(t *testing.T) {
		err := realtime_service.DistributeToUsers(ctx, "test.event", make(chan int), []int64{10})
		require.Error(t, err)
		appErr, ok := numan_error.AsAppError(err)
		require.True(t, ok)
		assert.Equal(t, http.StatusBadRequest, appErr.HTTPStatus)
		assert.Equal(t, numan_error.CodeInvalidPayload, appErr.Code)
	})

	t.Run("publishes to user channels successfully", func(t *testing.T) {
		err := realtime_service.DistributeToUsers(ctx, "test.event", map[string]int{"id": 1}, []int64{10, 20})
		require.NoError(t, err)
	})

	t.Run("returns CodeCacheError when redis fails", func(t *testing.T) {
		mr.SetFailCmd("PUBLISH", numan_error.New("simulated pubsub failure"))
		t.Cleanup(func() { mr.SetFailCmd("PUBLISH", nil) })

		err := realtime_service.DistributeToUsers(ctx, "test.event", map[string]int{"id": 1}, []int64{10})
		require.Error(t, err)
		appErr, ok := numan_error.AsAppError(err)
		require.True(t, ok)
		assert.Equal(t, http.StatusInternalServerError, appErr.HTTPStatus)
		assert.Equal(t, numan_error.CodeCacheError, appErr.Code)
	})
}

func TestDistributeToCommunity(t *testing.T) {
	mr := test.SetupTestRedis(t)
	ctx := context.Background()

	t.Run("returns CodeInvalidPayload on unmarshalable payload", func(t *testing.T) {
		err := realtime_service.DistributeToCommunity(ctx, "test.event", make(chan int), 99)
		require.Error(t, err)
		appErr, ok := numan_error.AsAppError(err)
		require.True(t, ok)
		assert.Equal(t, http.StatusBadRequest, appErr.HTTPStatus)
		assert.Equal(t, numan_error.CodeInvalidPayload, appErr.Code)
	})

	t.Run("publishes to community channel successfully", func(t *testing.T) {
		err := realtime_service.DistributeToCommunity(ctx, "test.event", map[string]int{"id": 2}, 99)
		require.NoError(t, err)
	})

	t.Run("returns CodeCacheError when redis fails", func(t *testing.T) {
		mr.SetFailCmd("PUBLISH", numan_error.New("simulated community pubsub failure"))
		t.Cleanup(func() { mr.SetFailCmd("PUBLISH", nil) })

		err := realtime_service.DistributeToCommunity(ctx, "test.event", map[string]int{"id": 2}, 99)
		require.Error(t, err)
		appErr, ok := numan_error.AsAppError(err)
		require.True(t, ok)
		assert.Equal(t, http.StatusInternalServerError, appErr.HTTPStatus)
		assert.Equal(t, numan_error.CodeCacheError, appErr.Code)
	})
}

func TestBroadcastToConversation(t *testing.T) {
	mr := test.SetupTestRedis(t)
	ctx := context.Background()

	t.Run("propagates cache not found without double-wrapping", func(t *testing.T) {
		err := realtime_service.BroadcastToConversation(ctx, 40404, "member.joined", map[string]string{"ok": "1"})
		require.Error(t, err)
		appErr, ok := numan_error.AsAppError(err)
		require.True(t, ok)
		assert.Equal(t, http.StatusNotFound, appErr.HTTPStatus)
		assert.Equal(t, numan_error.CodeNotFound, appErr.Code)
		// Verify no double wrapping: inner error is NOT another *AppError
		innerAppErr, innerIsAppErr := numan_error.AsAppError(appErr.Unwrap())
		assert.Nil(t, innerAppErr)
		assert.False(t, innerIsAppErr)
	})

	t.Run("routes public community to DistributeToCommunity", func(t *testing.T) {
		require.NoError(t, object_cache_service.SetConversationInObjectCache(ctx, conversation_models.ConversationPayload{
			ID:   5001,
			Type: variables.ConversationTypeCommunityPub,
		}))

		err := realtime_service.BroadcastToConversation(ctx, 5001, "message.created", map[string]int{"id": 1})
		require.NoError(t, err)
	})

	t.Run("routes group conversation to DistributeToUsers", func(t *testing.T) {
		require.NoError(t, object_cache_service.SetConversationInObjectCache(ctx, conversation_models.ConversationPayload{
			ID:   5002,
			Type: variables.ConversationTypeGroup,
		}))
		require.NoError(t, redis.ConvParticipants.SAdd(ctx, int64(5002), "10", "20"))

		err := realtime_service.BroadcastToConversation(ctx, 5002, "message.created", map[string]int{"id": 2})
		require.NoError(t, err)
	})

	t.Run("returns nil when group has no participants", func(t *testing.T) {
		require.NoError(t, object_cache_service.SetConversationInObjectCache(ctx, conversation_models.ConversationPayload{
			ID:   5003,
			Type: variables.ConversationTypeGroup,
		}))

		err := realtime_service.BroadcastToConversation(ctx, 5003, "message.created", map[string]int{"id": 3})
		require.NoError(t, err)
	})

	t.Run("returns CodeCacheError when ConvParticipants.SMembers fails", func(t *testing.T) {
		require.NoError(t, object_cache_service.SetConversationInObjectCache(ctx, conversation_models.ConversationPayload{
			ID:   5004,
			Type: variables.ConversationTypeDirect,
		}))
		mr.SetFailCmd("SMEMBERS", numan_error.New("simulated smembers failure"))
		t.Cleanup(func() { mr.SetFailCmd("SMEMBERS", nil) })

		err := realtime_service.BroadcastToConversation(ctx, 5004, "message.created", map[string]int{"id": 4})
		require.Error(t, err)
		appErr, ok := numan_error.AsAppError(err)
		require.True(t, ok)
		assert.Equal(t, http.StatusInternalServerError, appErr.HTTPStatus)
		assert.Equal(t, numan_error.CodeCacheError, appErr.Code)
	})
}
