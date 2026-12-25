package article_handlers_benchmark_test

import (
	"bytes"
	"context"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"testing"

	admin_article_handlers "github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/admin_handlers/article_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/article_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/media_models"
	infraMinio "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/minio"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func BenchmarkCreateArticleHandler_Alias(b *testing.B) {
	gin.SetMode(gin.TestMode)
	b.Setenv("PUBLIC_MEDIA_BASE_URL", "https://cdn.numan.app/public")
	env := test.SetupRealBenchEnvTB(b)
	require.NoError(b, pkg.InitSnowflake(1))

	ctx := context.Background()
	require.NoError(b, env.FlushRedis(ctx))
	now := domain.NowMillis()
	mdID, coverID := int64(5101), int64(5102)
	require.NoError(b, object_cache_service.SetMediaInObjectCache(ctx, media_models.MediaPayload{
		ID: mdID, OwnerID: 9001, StoragePath: "articles/flore.md", Visibility: variables.MediaVisibilityPending, CreatedAt: now, UpdatedAt: now,
	}))
	require.NoError(b, object_cache_service.SetMediaInObjectCache(ctx, media_models.MediaPayload{
		ID: coverID, OwnerID: 9001, StoragePath: "articles/cover.avif", Visibility: variables.MediaVisibilityPending, CreatedAt: now, UpdatedAt: now,
	}))

	r := gin.New()
	r.POST("/admin/articles/set", func(c *gin.Context) {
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
		doBenchJSONRequest(b, r, http.MethodPost, "/admin/articles/set", payload)
	}
}

func BenchmarkUploadArticleAssetHandler_Alias(b *testing.B) {
	gin.SetMode(gin.TestMode)
	b.Setenv("PUBLIC_MEDIA_BASE_URL", "https://cdn.numan.app/public")
	b.Setenv("MINIO_PUBLIC_BUCKET_NAME", "numan-public")

	env := test.SetupRealBenchEnvTB(b)
	require.NoError(b, env.FlushRedis(context.Background()))
	origMinio := infraMinio.MinioClient
	fakeS3, minioClient := test.SetupTestMinio(&testing.T{})
	infraMinio.MinioClient = minioClient
	b.Cleanup(func() {
		fakeS3.Server.Close()
		infraMinio.MinioClient = origMinio
	})
	require.NoError(b, pkg.InitSnowflake(1))

	r := gin.New()
	r.POST("/admin/articles/upload", func(c *gin.Context) {
		c.Set("userID", int64(9001))
		c.Set("user_grade", variables.UserGradeAdmin)
		admin_article_handlers.UploadArticleAssetHandler(c)
	})

	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	fw, err := mw.CreateFormFile("file", "flore.md")
	require.NoError(b, err)
	_, err = fw.Write([]byte("# Café de Flore\n\nContenu benchmark Markdown.\n"))
	require.NoError(b, err)
	require.NoError(b, mw.Close())
	rawBody := body.Bytes()
	contentType := mw.FormDataContentType()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		req := httptest.NewRequest(http.MethodPost, "/admin/articles/upload", bytes.NewReader(rawBody))
		req.Header.Set("Content-Type", contentType)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code < 200 || w.Code >= 300 {
			b.Fatalf("expected 2xx, got %d: %s", w.Code, w.Body.String())
		}
	}
}

func TestRunAllBenchmarks(t *testing.T) {
	test.WriteBaseBenchmarkReport(t, "admin_handlers/article_handlers", baseAdminArticleBenchmarks())
	test.WriteStressBenchmarkReport(t, "admin_handlers/article_handlers", stressAdminArticleBenchmarks())
}

func BenchmarkAll(b *testing.B) {
	for _, entry := range baseAdminArticleBenchmarks() {
		b.Run(entry.Name, entry.Fn)
	}
	for _, entry := range stressAdminArticleBenchmarks() {
		b.Run(entry.Name, entry.Fn)
	}
}
