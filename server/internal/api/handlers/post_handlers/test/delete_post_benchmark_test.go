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
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/post_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func BenchmarkDeletePostHandler(b *testing.B) {
	gin.SetMode(gin.TestMode)
	env := test.SetupRealBenchEnvTB(b)
	ctx := context.Background()
	_ = env.FlushRedis(ctx)
	nowMs := domain.NowMillis()

	r := gin.New()
	r.DELETE("/posts/delete", func(c *gin.Context) {
		c.Set("userID", int64(1001))
		post_handlers.DeletePostHandler(c)
	})
	payload, _ := json.Marshal(post_models.DeletePostInput{PostID: 5201})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		require.NoError(b, object_cache_service.SetPostInObjectCache(ctx, post_models.PostPayload{
			ID: 5201, UserID: 1001, Content: "Post à supprimer", Visibility: variables.PostVisibilityAll, CreatedAt: nowMs, UpdatedAt: nowMs,
		}))
		b.StartTimer()
		req := httptest.NewRequest(http.MethodDelete, "/posts/delete", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
		}
	}
}
