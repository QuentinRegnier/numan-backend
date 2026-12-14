package notification_handlers_benchmark_test

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/notification_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/notification_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func BenchmarkGetNotificationsHandler(b *testing.B) {
	gin.SetMode(gin.TestMode)
	_ = test.SetupTestRedisTB(b)
	ctx := context.Background()
	now := domain.NowMillis()
	require.NoError(b, redis.UsersLite.SetObject(ctx, int64(2002), lite_models.UserLiteRequest{ID: 2002, Username: "bob"}))
	require.NoError(b, object_cache_service.SetNotificationInObjectCache(ctx, notification_models.NotificationPayload{
		ID: 9001, UserID: 1001, ActorID: 2002, Type: "like", CreatedAt: now,
	}))
	require.NoError(b, redis.NotificationsZSet.ZAdd(ctx, int64(1001), float64(now), strconv.FormatInt(9001, 10)))

	r := gin.New()
	r.POST("/notifications/get", func(c *gin.Context) {
		c.Set("userID", int64(1001))
		notification_handlers.GetNotificationsHandler(c)
	})
	payload := []byte(`{"limit":1,"offset":0}`)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		req := httptest.NewRequest(http.MethodPost, "/notifications/get", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
		}
	}
}
