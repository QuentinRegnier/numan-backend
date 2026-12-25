package sync_handlers_benchmark_test

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/sync_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/user_settings_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func BenchmarkSyncIdentityHandler(b *testing.B) {
	gin.SetMode(gin.TestMode)
	env := test.SetupRealBenchEnvTB(b)
	ctx := context.Background()
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	env.SeedRealDataset(b, ctx, ds)

	require.NoError(b, object_cache_service.SetUserSettings(ctx, user_settings_models.UserSettingsPayload{
		ID:        1,
		UserID:    ds.PrimaryUserID,
		UpdatedAt: ds.NowMs,
	}))

	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("trace_id", "bench-sync-identity")
		c.Set("userID", ds.PrimaryUserID)
		c.Next()
	})
	r.POST("/sync/identity", sync_handlers.SyncIdentityHandler)

	body := []byte(`{"profile_updated_at":0,"settings_updated_at":0}`)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		req := httptest.NewRequest(http.MethodPost, "/sync/identity", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
		}
	}
}
