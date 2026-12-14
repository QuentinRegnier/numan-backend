package sync_handlers_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/notification_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/sync_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSyncActivityHandler(t *testing.T) {
	t.Run("200_up_to_date_activity_returns_no_update", func(t *testing.T) {
		_ = test.SetupTestRedis(t)
		ctx := context.Background()
		now := domain.NowMillis()
		require.NoError(t, redis.UsersLite.SetObject(ctx, int64(2002), lite_models.UserLiteRequest{ID: 2002, Username: "bob"}))
		require.NoError(t, object_cache_service.SetNotificationInObjectCache(ctx, notification_models.NotificationPayload{
			ID: 9001, UserID: 42, ActorID: 2002, Type: "like", CreatedAt: now,
		}))
		require.NoError(t, redis.NotificationsZSet.ZAdd(ctx, int64(42), float64(now), strconv.FormatInt(9001, 10)))

		r := setupSyncRouter(int64(42))
		w := performSyncRequest(r, "/sync/activity", map[string]any{
			"client_updated_at": now + 1000,
			"read_up_to_id":     9001,
		})
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

		var out sync_models.SyncActivityOutput
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		assert.False(t, out.NeedUpdate)
	})

	t.Run("401_missing_userID", func(t *testing.T) {
		_ = test.SetupTestRedis(t)
		r := setupSyncRouter(nil)
		w := performSyncRequest(r, "/sync/activity", map[string]any{"client_updated_at": 0})
		require.Equal(t, http.StatusUnauthorized, w.Code)
	})

	t.Run("400_negative_cursor", func(t *testing.T) {
		_ = test.SetupTestRedis(t)
		r := setupSyncRouter(int64(42))
		w := performSyncRequest(r, "/sync/activity", map[string]any{"client_updated_at": -5})
		require.Equal(t, http.StatusBadRequest, w.Code)
	})
}
