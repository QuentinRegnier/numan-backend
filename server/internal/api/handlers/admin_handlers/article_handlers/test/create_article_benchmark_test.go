package article_handlers_benchmark_test

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	admin_article_handlers "github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/admin_handlers/article_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/article_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/media_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func BenchmarkCreateArticleHandler(b *testing.B) {
	gin.SetMode(gin.TestMode)
	b.Setenv("PUBLIC_MEDIA_BASE_URL", "https://cdn.numan.app/public")
	env := test.SetupRealBenchEnvTB(b)
	require.NoError(b, pkg.InitSnowflake(1))

	ctx := context.Background()
	require.NoError(b, env.FlushRedis(ctx))
	now := domain.NowMillis()
	mdID, coverID := int64(5001), int64(5002)
	require.NoError(b, object_cache_service.SetMediaInObjectCache(ctx, media_models.MediaPayload{
		ID: mdID, OwnerID: 9001, StoragePath: "articles/flore.md", Visibility: variables.MediaVisibilityPending, CreatedAt: now, UpdatedAt: now,
	}))
	require.NoError(b, object_cache_service.SetMediaInObjectCache(ctx, media_models.MediaPayload{
		ID: coverID, OwnerID: 9001, StoragePath: "articles/cover.avif", Visibility: variables.MediaVisibilityPending, CreatedAt: now, UpdatedAt: now,
	}))

	r := gin.New()
	r.POST("/admin/articles/create", func(c *gin.Context) {
		c.Set("userID", int64(9001))
		c.Set("user_grade", variables.UserGradeAdmin)
		admin_article_handlers.CreateArticleHandler(c)
	})

	visPub := variables.ArticleVisibilityPublished
	payload, err := json.Marshal(article_models.CreateArticleInput{
		Title:           "Café de Flore",
		Summary:         "Guide complet du célèbre café parisien.",
		CoverMediaID:    coverID,
		MarkdownMediaID: mdID,
		Visibility:      &visPub,
	})
	require.NoError(b, err)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		doBenchJSONRequest(b, r, http.MethodPost, "/admin/articles/create", payload)
	}
}
