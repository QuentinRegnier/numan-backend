package notification_handlers_benchmark_test

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/notification_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/media_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

const stressNotifPageSize = 50

func stressNotificationBenchmarks() []test.StressBenchEntry {
	return []test.StressBenchEntry{
		{Name: "BenchmarkStressGetNotifications_Redis", Route: "POST /notifications/get", Mode: test.StressModeRedis, Volume: "200 notifs", Fn: BenchmarkStressGetNotifications_Redis},
		{Name: "BenchmarkStressGetNotifications_Mongo", Route: "POST /notifications/get", Mode: test.StressModeMongo, Volume: "200 notifs", Fn: BenchmarkStressGetNotifications_Mongo},
		{Name: "BenchmarkStressGetNotifications_Postgres", Route: "POST /notifications/get", Mode: test.StressModePostgres, Volume: "200 notifs", Fn: BenchmarkStressGetNotifications_Postgres},

		{Name: "BenchmarkStressReadNotifications_Redis", Route: "POST /notifications/read", Mode: test.StressModeRedis, Volume: "200 notifs", Fn: BenchmarkStressReadNotifications_Redis},
		{Name: "BenchmarkStressReadNotifications_Mongo", Route: "POST /notifications/read", Mode: test.StressModeMongo, Volume: "200 notifs", Fn: BenchmarkStressReadNotifications_Mongo},
		{Name: "BenchmarkStressReadNotifications_Postgres", Route: "POST /notifications/read", Mode: test.StressModePostgres, Volume: "200 notifs", Fn: BenchmarkStressReadNotifications_Postgres},
	}
}

func BenchmarkStressGetNotifications_Redis(b *testing.B) {
	benchStressGetNotifications(b, test.StressModeRedis)
}
func BenchmarkStressGetNotifications_Mongo(b *testing.B) {
	benchStressGetNotifications(b, test.StressModeMongo)
}
func BenchmarkStressGetNotifications_Postgres(b *testing.B) {
	benchStressGetNotifications(b, test.StressModePostgres)
}

func BenchmarkStressReadNotifications_Redis(b *testing.B) {
	benchStressReadNotifications(b, test.StressModeRedis)
}
func BenchmarkStressReadNotifications_Mongo(b *testing.B) {
	benchStressReadNotifications(b, test.StressModeMongo)
}
func BenchmarkStressReadNotifications_Postgres(b *testing.B) {
	benchStressReadNotifications(b, test.StressModePostgres)
}

func benchStressGetNotifications(b *testing.B, mode string) {
	gin.SetMode(gin.TestMode)
	env := test.SetupRealBenchEnvTB(b)
	ctx := context.Background()
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	env.SeedRealDataset(b, ctx, ds)

	switch mode {
	case test.StressModeRedis:
		for _, u := range ds.Users {
			require.NoError(b, redis.Media.SetObjectInt64(ctx, u.Lite.ProfilePictureID, media_models.MediaPayload{
				ID:          u.Lite.ProfilePictureID,
				OwnerID:     u.Lite.ID,
				StoragePath: "avatars/" + strconv.FormatInt(u.Lite.ID, 10) + ".avif",
				Visibility:  variables.MediaVisibilityPublic,
				CreatedAt:   ds.NowMs,
				UpdatedAt:   ds.NowMs,
			}))
		}
		for _, nf := range ds.Notifications {
			require.NoError(b, object_cache_service.SetNotificationInObjectCache(ctx, nf))
			require.NoError(b, redis.NotificationsZSet.ZAdd(ctx, ds.PrimaryUserID, float64(nf.CreatedAt), strconv.FormatInt(nf.ID, 10)))
		}
	case test.StressModePostgres:
		// Notifications have no L3 PostgreSQL table by design.
		require.NoError(b, env.CleanMongo(ctx))
	}

	r := gin.New()
	r.POST("/notifications/get", func(c *gin.Context) {
		c.Set("userID", ds.PrimaryUserID)
		notification_handlers.GetNotificationsHandler(c)
	})
	payload := []byte(fmt.Sprintf(`{"limit":%d,"offset":0}`, stressNotifPageSize))

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		test.ResetL1ForFallback(b, mode, nil)
		req := httptest.NewRequest(http.MethodPost, "/notifications/get", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("mode=%s expected 200, got %d: %s", mode, w.Code, w.Body.String())
		}
	}
}

func benchStressReadNotifications(b *testing.B, mode string) {
	gin.SetMode(gin.TestMode)
	env := test.SetupRealBenchEnvTB(b)
	ctx := context.Background()
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	env.SeedRealDataset(b, ctx, ds)

	switch mode {
	case test.StressModeRedis:
		for _, nf := range ds.Notifications {
			require.NoError(b, object_cache_service.SetNotificationInObjectCache(ctx, nf))
			require.NoError(b, redis.NotificationsZSet.ZAdd(ctx, ds.PrimaryUserID, float64(nf.CreatedAt), strconv.FormatInt(nf.ID, 10)))
		}
	case test.StressModePostgres:
		require.NoError(b, env.CleanMongo(ctx))
	}

	r := gin.New()
	r.POST("/notifications/read", func(c *gin.Context) {
		c.Set("userID", ds.PrimaryUserID)
		notification_handlers.ReadNotificationsHandler(c)
	})
	lastNotifID := ds.Notifications[len(ds.Notifications)-1].ID
	payload := []byte(fmt.Sprintf(`{"read_up_to_id":%d}`, lastNotifID))

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		test.ResetL1ForFallback(b, mode, nil)
		req := httptest.NewRequest(http.MethodPost, "/notifications/read", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("mode=%s expected 200, got %d: %s", mode, w.Code, w.Body.String())
		}
	}
}
