package post_handlers_benchmark_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/post_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/media_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/post_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func BenchmarkCreatePostHandler(b *testing.B) {
	gin.SetMode(gin.TestMode)
	env := test.SetupRealBenchEnvTB(b)
	require.NoError(b, pkg.InitSnowflake(1))
	ctx := context.Background()
	_ = env.FlushRedis(ctx)
	now := domain.NowMillis()
	require.NoError(b, cache_service.UpdateUserLiteInSpeedCache(ctx, lite_models.UserLiteRequest{
		ID: 1001, Username: "post_author", Grade: variables.UserGradeUser, TrustScore: 0.90,
	}))

	r := gin.New()
	r.POST("/posts/set", func(c *gin.Context) {
		c.Set("userID", int64(1001))
		post_handlers.CreatePostHandler(c)
	})
	payload, _ := json.Marshal(post_models.CreatePostInput{
		Content: "Post benchmark #golang", Hashtags: []string{"golang"}, MediaIDs: []int64{9501}, Visibility: variables.PostVisibilityAll, LangISO: "fr",
	})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		require.NoError(b, object_cache_service.SetMediaInObjectCache(ctx, media_models.MediaPayload{
			ID: 9501, OwnerID: 1001, StoragePath: "posts/9501.avif", Visibility: variables.MediaVisibilityPending, CreatedAt: now, UpdatedAt: now,
		}))
		b.StartTimer()
		req := httptest.NewRequest(http.MethodPost, "/posts/set", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code < 200 || w.Code >= 300 {
			b.Fatalf("expected 2xx, got %d: %s", w.Code, w.Body.String())
		}
	}
}
