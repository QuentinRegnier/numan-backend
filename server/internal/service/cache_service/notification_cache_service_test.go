package cache_service

import (
	"context"
	"net/http"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/notification_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNotificationCacheService(t *testing.T) {
	ctx := context.Background()

	t.Run("AddNotificationToZSET, GetNotificationIDsFromZSET, PurgeNotificationsZSET, TouchActivityTimestamp", func(t *testing.T) {
		srv := test.SetupTestRedis(t)
		userID := int64(15)

		require.NoError(t, AddNotificationToZSET(ctx, userID, 1001, 1000))
		require.NoError(t, AddNotificationToZSET(ctx, userID, 1002, 2000))

		ids, err := GetNotificationIDsFromZSET(ctx, userID, 0, 10)
		require.NoError(t, err)
		assert.Equal(t, []int64{1002, 1001}, ids)

		// Best-effort RefreshTTL on GetNotificationIDsFromZSET logs warning and still returns IDs
		srv.SetFailCmd("EXPIRE", numan_error.New("expire warn"))
		ids, err = GetNotificationIDsFromZSET(ctx, userID, 0, 10)
		require.NoError(t, err)
		assert.Equal(t, []int64{1002, 1001}, ids)
		srv.SetFailCmd("EXPIRE", nil)

		// Purge
		require.NoError(t, PurgeNotificationsZSET(ctx, userID))
		ids, err = GetNotificationIDsFromZSET(ctx, userID, 0, 10)
		require.NoError(t, err)
		assert.Empty(t, ids)

		// TouchActivityTimestamp
		ts := TouchActivityTimestamp(ctx, userID)
		assert.Greater(t, ts, int64(0))

		srv.SetFailCmd("SET", numan_error.New("set warn"))
		ts = TouchActivityTimestamp(ctx, userID)
		assert.Greater(t, ts, int64(0))
		srv.SetFailCmd("SET", nil)
	})

	t.Run("Error Paths return wrapped AppError", func(t *testing.T) {
		srv := test.SetupTestRedis(t)
		var appErr *numan_error.AppError

		// EVAL failure in AddNotificationToZSET (ZADD + ZCARD + EXPIRE are atomic in Lua)
		srv.SetFailCmd("EVAL", numan_error.New("eval err"))
		err := AddNotificationToZSET(ctx, 1, 100, 1000)
		require.ErrorAs(t, err, &appErr)
		assert.Equal(t, http.StatusInternalServerError, appErr.HTTPStatus)
		assert.Equal(t, numan_error.CodeCacheError, appErr.Code)
		srv.SetFailCmd("EVAL", nil)

		// ZREVRANGE failure in GetNotificationIDsFromZSET
		srv.SetFailCmd("ZREVRANGE", numan_error.New("zrev err"))
		_, err = GetNotificationIDsFromZSET(ctx, 1, 0, 10)
		require.ErrorAs(t, err, &appErr)
		assert.Equal(t, numan_error.CodeCacheError, appErr.Code)
		srv.SetFailCmd("ZREVRANGE", nil)

		// DEL failure in PurgeNotificationsZSET
		srv.SetFailCmd("DEL", numan_error.New("del err"))
		err = PurgeNotificationsZSET(ctx, 1)
		require.ErrorAs(t, err, &appErr)
		assert.Equal(t, numan_error.CodeCacheError, appErr.Code)
	})

	t.Run("AddUserNotificationsToZSETBatch and AddNotificationsToZSETBatch", func(t *testing.T) {
		_ = test.SetupTestRedis(t)
		userID := int64(77)

		batch := make([]notification_models.NotificationPayload, 105)
		for i := range batch {
			batch[i] = notification_models.NotificationPayload{
				ID:        int64(5000 + i),
				UserID:    userID,
				ActorID:   2000,
				Type:      "post_like",
				CreatedAt: int64(1700000000000 + i*1000),
			}
		}
		require.NoError(t, AddUserNotificationsToZSETBatch(ctx, userID, batch))

		ids, err := GetNotificationIDsFromZSET(ctx, userID, 0, 100)
		require.NoError(t, err)
		require.Len(t, ids, 100)
		assert.Equal(t, int64(5104), ids[0])
		assert.Equal(t, int64(5005), ids[99])

		// Multi-user batch via AddNotificationsToZSETBatch
		multi := []notification_models.NotificationPayload{
			{ID: 6001, UserID: 88, ActorID: 2001, Type: "repost", CreatedAt: 1700000001000},
			{ID: 6002, UserID: 89, ActorID: 2002, Type: "repost", CreatedAt: 1700000002000},
		}
		require.NoError(t, AddNotificationsToZSETBatch(ctx, multi))

		ids88, err := GetNotificationIDsFromZSET(ctx, 88, 0, 10)
		require.NoError(t, err)
		assert.Equal(t, []int64{6001}, ids88)

		ids89, err := GetNotificationIDsFromZSET(ctx, 89, 0, 10)
		require.NoError(t, err)
		assert.Equal(t, []int64{6002}, ids89)
	})
}
