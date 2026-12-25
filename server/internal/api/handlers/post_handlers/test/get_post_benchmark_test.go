package post_handlers_benchmark_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/post_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/comment_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/post_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func BenchmarkGetPostHandler(b *testing.B) {
	gin.SetMode(gin.TestMode)
	env := test.SetupRealBenchEnvTB(b)
	ctx := context.Background()
	_ = env.FlushRedis(ctx)
	now := domain.NowTime().UTC()
	nowMs := domain.TimeToMillis(now)

	require.NoError(b, cache_service.UpdateUserLiteInSpeedCache(ctx, lite_models.UserLiteRequest{ID: 1001, Username: "post_author", Grade: variables.UserGradeUser}))
	require.NoError(b, object_cache_service.SetPostInObjectCache(ctx, post_models.PostPayload{
		ID: 5202, UserID: 1001, Content: "Post bench", Visibility: variables.PostVisibilityAll, CommentCount: 1, CreatedAt: nowMs, UpdatedAt: nowMs,
	}))
	require.NoError(b, object_cache_service.SetCommentInObjectCache(ctx, comment_models.CommentPayload{
		ID: 52021, PostID: 5202, UserID: 1001, Content: "Comment", CreatedAt: now.Format(time.RFC3339), UpdatedAt: now.Format(time.RFC3339),
	}))
	require.NoError(b, redis.PostComments.ZAdd(ctx, int64(5202), float64(nowMs), strconv.FormatInt(52021, 10)))
	require.NoError(b, redis.UserRepostsIndex.ZAdd(ctx, int64(1001), 0, variables.UserRepostsEmptyMarker))

	r := gin.New()
	r.POST("/posts/get", func(c *gin.Context) {
		c.Set("userID", int64(1001))
		post_handlers.GetPostHandler(c)
	})
	payload, _ := json.Marshal(post_models.GetPostInput{PostIDs: []int64{5202}})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		req := httptest.NewRequest(http.MethodPost, "/posts/get", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
		}
	}
}
