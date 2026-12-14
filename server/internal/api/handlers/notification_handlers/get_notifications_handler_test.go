package notification_handlers_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/notification_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGetNotificationsHandler(t *testing.T) {
	_ = test.SetupTestRedis(t)
	ctx := context.Background()
	now := domain.NowMillis()
	require.NoError(t, redis.UsersLite.SetObject(ctx, int64(2002), lite_models.UserLiteRequest{ID: 2002, Username: "bob"}))
	require.NoError(t, object_cache_service.SetNotificationInObjectCache(ctx, notification_models.NotificationPayload{
		ID: 9001, UserID: 1001, ActorID: 2002, Type: "like", CreatedAt: now,
	}))
	require.NoError(t, redis.NotificationsZSet.ZAdd(ctx, int64(1001), float64(now), strconv.FormatInt(9001, 10)))

	t.Run("200 OK returns notifications list", func(t *testing.T) {
		r := setupNotificationTestRouter(int64(1001))
		body, _ := json.Marshal(notification_models.GetNotificationsInput{Limit: 1, Offset: 0})
		req := httptest.NewRequest(http.MethodPost, "/notifications/get", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	})

	t.Run("400 Bad Request and 401 Unauthorized", func(t *testing.T) {
		r := setupNotificationTestRouter(int64(1001))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/notifications/get", bytes.NewBufferString(`{bad`)))
		assert.Equal(t, http.StatusBadRequest, w.Code)

		w2 := httptest.NewRecorder()
		setupNotificationTestRouter(nil).ServeHTTP(w2, httptest.NewRequest(http.MethodPost, "/notifications/get", bytes.NewBufferString(`{}`)))
		assert.Equal(t, http.StatusUnauthorized, w2.Code)
	})
}
