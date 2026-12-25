package repost_handlers_benchmark_test

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/repost_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/comment_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/post_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func setupRepostBench(b *testing.B, postID int64) *gin.Engine {
	b.Helper()
	gin.SetMode(gin.TestMode)
	env := test.SetupRealBenchEnvTB(b)
	require.NoError(b, pkg.InitSnowflake(1))
	ctx := context.Background()
	_ = env.FlushRedis(ctx)
	now := domain.NowTime().UTC()
	nowMs := domain.TimeToMillis(now)

	require.NoError(b, cache_service.UpdateUserLiteInSpeedCache(ctx, lite_models.UserLiteRequest{ID: 1001, Username: "author_r", Grade: variables.UserGradeUser, TrustScore: 0.90}))
	require.NoError(b, cache_service.UpdateUserLiteInSpeedCache(ctx, lite_models.UserLiteRequest{ID: 2002, Username: "reposter_r", Grade: variables.UserGradeUser, TrustScore: 0.90}))
	require.NoError(b, object_cache_service.SetPostInObjectCache(ctx, post_models.PostPayload{
		ID: postID, UserID: 1001, Content: "Post repost bench", Visibility: variables.PostVisibilityAll, CommentCount: 1, CreatedAt: nowMs, UpdatedAt: nowMs,
	}))
	require.NoError(b, object_cache_service.SetCommentInObjectCache(ctx, comment_models.CommentPayload{
		ID: postID*10 + 1, PostID: postID, UserID: 1001, Content: "Comment",
		CreatedAt: now.Format(time.RFC3339), UpdatedAt: now.Format(time.RFC3339),
	}))
	require.NoError(b, redis.PostComments.ZAdd(ctx, postID, float64(nowMs), strconv.FormatInt(postID*10+1, 10)))

	r := gin.New()
	r.Use(func(c *gin.Context) { c.Set("userID", int64(2002)); c.Next() })
	r.POST("/repost/set", repost_handlers.CreateRepostHandler)
	r.POST("/repost/delete", repost_handlers.DeleteRepostHandler)
	r.POST("/repost/user/get", repost_handlers.GetUserRepostsHandler)
	return r
}

func doRepostBenchReq(b *testing.B, r *gin.Engine, path string, payload []byte) {
	b.Helper()
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code < 200 || w.Code >= 300 {
		b.Fatalf("expected 2xx for POST %s, got %d: %s", path, w.Code, w.Body.String())
	}
}

func BenchmarkCreateRepostHandler(b *testing.B) {
	r := setupRepostBench(b, 5401)
	payload := []byte(`{"post_id":5401}`)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		doRepostBenchReq(b, r, "/repost/set", payload)
		b.StopTimer()
		doRepostBenchReq(b, r, "/repost/delete", payload)
		b.StartTimer()
	}
}
