package sync_handlers_benchmark_test

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/sync_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/notification_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/gin-gonic/gin"
)

func BenchmarkSyncActivityHandler(b *testing.B) {
	gin.SetMode(gin.TestMode)
	env := test.SetupRealBenchEnvTB(b)
	ctx := context.Background()
	_ = env.FlushRedis(ctx)

	now := domain.NowMillis()
	if err := redis.UsersLite.SetObject(ctx, int64(2002), lite_models.UserLiteRequest{ID: 2002, Username: "bob"}); err != nil {
		b.Fatalf("seed actor failed: %v", err)
	}
	if err := object_cache_service.SetNotificationInObjectCache(ctx, notification_models.NotificationPayload{
		ID: 9001, UserID: 42, ActorID: 2002, Type: "like", CreatedAt: now,
	}); err != nil {
		b.Fatalf("seed notif failed: %v", err)
	}
	if err := redis.NotificationsZSet.ZAdd(ctx, int64(42), float64(now), strconv.FormatInt(9001, 10)); err != nil {
		b.Fatalf("seed notif zset failed: %v", err)
	}

	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("trace_id", "bench-sync-activity")
		c.Set("userID", int64(42))
		c.Next()
	})
	r.POST("/sync/activity", sync_handlers.SyncActivityHandler)

	body := []byte(fmt.Sprintf(`{"client_updated_at":%d,"read_up_to_id":9001}`, now+1000))

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		req := httptest.NewRequest(http.MethodPost, "/sync/activity", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
		}
	}
}
