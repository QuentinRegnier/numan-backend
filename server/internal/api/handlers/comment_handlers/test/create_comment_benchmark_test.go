package comment_handlers_benchmark_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/comment_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/comment_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/post_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func BenchmarkCreateCommentHandler(b *testing.B) {
	gin.SetMode(gin.TestMode)
	_ = test.SetupTestRedisTB(b)
	require.NoError(b, pkg.InitSnowflake(1))

	ctx := context.Background()
	nowMs := domain.NowMillis()
	require.NoError(b, cache_service.UpdateUserLiteInSpeedCache(ctx, lite_models.UserLiteRequest{ID: 1001, Username: "bench_user", Grade: variables.UserGradeUser}))
	require.NoError(b, object_cache_service.SetPostInObjectCache(ctx, post_models.PostPayload{
		ID: 5001, UserID: 1001, Content: "Post parent", Visibility: variables.PostVisibilityAll, CreatedAt: nowMs, UpdatedAt: nowMs,
	}))

	r := gin.New()
	r.POST("/comment/set", func(c *gin.Context) {
		c.Set("userID", int64(1001))
		comment_handlers.CreateCommentHandler(c)
	})

	payload, _ := json.Marshal(comment_models.CreateCommentInput{PostID: 5001, Content: "Super commentaire !"})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		req := httptest.NewRequest(http.MethodPost, "/comment/set", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
		}
	}
}
