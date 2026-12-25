package article_handlers_benchmark_test

import (
	"bytes"
	"context"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"testing"

	admin_article_handlers "github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/admin_handlers/article_handlers"
	infraMinio "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/minio"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func BenchmarkUploadArticleAssetHandler(b *testing.B) {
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
	r.POST("/admin/articles/media/upload", func(c *gin.Context) {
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
		req := httptest.NewRequest(http.MethodPost, "/admin/articles/media/upload", bytes.NewReader(rawBody))
		req.Header.Set("Content-Type", contentType)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code < 200 || w.Code >= 300 {
			b.Fatalf("expected 2xx, got %d: %s", w.Code, w.Body.String())
		}
	}
}
