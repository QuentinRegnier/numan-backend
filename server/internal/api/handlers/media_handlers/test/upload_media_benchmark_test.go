package media_handlers_benchmark_test

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/png"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/media_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	infraMinio "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/minio"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func BenchmarkUploadMediaHandler(b *testing.B) {
	gin.SetMode(gin.TestMode)
	_ = test.SetupTestRedisTB(b)
	require.NoError(b, pkg.InitSnowflake(1))
	origMinio := infraMinio.MinioClient
	fakeS3, minioClient := test.SetupTestMinio(&testing.T{})
	fakeS3.SeedObject("bench-bucket", "placeholder", []byte("ok"))
	infraMinio.MinioClient = minioClient
	b.Cleanup(func() {
		fakeS3.Server.Close()
		infraMinio.MinioClient = origMinio
	})
	b.Setenv("MINIO_BUCKET_NAME", "bench-bucket")

	require.NoError(b, redis.UsersLite.SetObject(context.Background(), int64(1001), lite_models.UserLiteRequest{
		ID: 1001, Username: "trusted_user", TrustScore: 0.90,
	}))

	img := image.NewRGBA(image.Rect(0, 0, 8, 8))
	for x := 0; x < 8; x++ {
		for y := 0; y < 8; y++ {
			img.Set(x, y, color.RGBA{R: 120, G: 200, B: 80, A: 255})
		}
	}
	var pngBuf bytes.Buffer
	require.NoError(b, png.Encode(&pngBuf, img))

	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	fw, err := mw.CreateFormFile("file", "bench.png")
	require.NoError(b, err)
	_, err = fw.Write(pngBuf.Bytes())
	require.NoError(b, err)
	require.NoError(b, mw.Close())
	rawBody := body.Bytes()
	contentType := mw.FormDataContentType()

	r := gin.New()
	r.POST("/media/upload", func(c *gin.Context) {
		c.Set("userID", int64(1001))
		media_handlers.UploadMediaHandler(c)
	})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		req := httptest.NewRequest(http.MethodPost, "/media/upload", bytes.NewReader(rawBody))
		req.Header.Set("Content-Type", contentType)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code < 200 || w.Code >= 300 {
			b.Fatalf("expected 2xx, got %d: %s", w.Code, w.Body.String())
		}
	}
}
