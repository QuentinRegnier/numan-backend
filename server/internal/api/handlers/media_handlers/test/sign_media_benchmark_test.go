package media_handlers_benchmark_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/media_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/media_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/post_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func BenchmarkSignMediaHandler(b *testing.B) {
	gin.SetMode(gin.TestMode)
	env := test.SetupRealBenchEnvTB(b)
	b.Setenv("WATERMARK_HMAC_SECRET", "bench-watermark-hmac-secret-32-bytes!")
	b.Setenv("WATERMARK_SERVICE_URL", "https://media.numan.app")

	ctx := context.Background()
	_ = env.FlushRedis(ctx)
	now := domain.NowMillis()
	require.NoError(b, object_cache_service.SetMediaInObjectCache(ctx, media_models.MediaPayload{
		ID: 9001, OwnerID: 1001, StoragePath: "posts/9001.avif", Visibility: variables.MediaVisibilityPublic, CreatedAt: now, UpdatedAt: now,
	}))
	require.NoError(b, object_cache_service.SetPostInObjectCache(ctx, post_models.PostPayload{
		ID: 5001, UserID: 1001, Content: "Post bench", MediaIDs: []int64{9001}, Visibility: variables.PostVisibilityAll, CreatedAt: now, UpdatedAt: now,
	}))

	r := gin.New()
	r.POST("/media/sign", func(c *gin.Context) {
		c.Set("userID", int64(1001))
		media_handlers.SignMediaHandler(c)
	})
	payload, _ := json.Marshal(media_models.SignMediaInput{MediaID: 9001, PostID: 5001})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		req := httptest.NewRequest(http.MethodPost, "/media/sign", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
		}
	}
}
