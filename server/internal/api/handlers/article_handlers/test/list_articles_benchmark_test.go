package article_handlers_benchmark_test

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/article_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/article_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/media_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func BenchmarkListArticlesHandler(b *testing.B) {
	gin.SetMode(gin.TestMode)
	b.Setenv("PUBLIC_MEDIA_BASE_URL", "https://cdn.numan.app/public")
	env := test.SetupRealBenchEnvTB(b)

	ctx := context.Background()
	require.NoError(b, env.FlushRedis(ctx))
	now := domain.NowMillis()
	require.NoError(b, object_cache_service.SetMediaInObjectCache(ctx, media_models.MediaPayload{
		ID: 8201, OwnerID: 9001, StoragePath: "articles/doc.md", Visibility: variables.MediaVisibilityPublic, CreatedAt: now, UpdatedAt: now,
	}))
	for i := int64(0); i < 10; i++ {
		require.NoError(b, object_cache_service.SetArticleInCache(ctx, article_models.ArticlePayload{
			ID: 8301 + i, Title: "Article Publié", MarkdownMediaID: 8201,
			Visibility: variables.ArticleVisibilityPublished, CreatedAt: now + i, UpdatedAt: now + i,
		}))
	}

	r := gin.New()
	r.POST("/articles/list", func(c *gin.Context) {
		c.Set("userID", int64(1001))
		c.Set("user_grade", variables.UserGradeUser)
		article_handlers.ListArticlesHandler(c)
	})

	payload := []byte(`{"limit":10}`)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		req := httptest.NewRequest(http.MethodPost, "/articles/list", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
		}
	}
}
