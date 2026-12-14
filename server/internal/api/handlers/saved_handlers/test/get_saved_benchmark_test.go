package saved_handlers_benchmark_test

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/saved_handlers"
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
)

func seedSavedBenchData(b *testing.B, userID, authorID, postID int64) {
	b.Helper()
	ctx := context.Background()
	now := domain.NowTime().UTC()
	nowMs := domain.TimeToMillis(now)

	if err := cache_service.UpdateUserLiteInSpeedCache(ctx, lite_models.UserLiteRequest{
		ID: userID, Username: "bench_saver", Grade: variables.UserGradeUser, TrustScore: 0.90,
	}); err != nil {
		b.Fatalf("seed user failed: %v", err)
	}
	if err := cache_service.UpdateUserLiteInSpeedCache(ctx, lite_models.UserLiteRequest{
		ID: authorID, Username: "bench_author", Grade: variables.UserGradeUser, TrustScore: 0.90,
	}); err != nil {
		b.Fatalf("seed author failed: %v", err)
	}

	commentID := postID*10 + 1
	if err := object_cache_service.SetPostInObjectCache(ctx, post_models.PostPayload{
		ID:           postID,
		UserID:       authorID,
		Content:      "Bench saved post",
		Visibility:   variables.PostVisibilityAll,
		CommentCount: 1,
		CreatedAt:    nowMs,
		UpdatedAt:    nowMs,
	}); err != nil {
		b.Fatalf("seed post failed: %v", err)
	}
	if err := object_cache_service.SetCommentInObjectCache(ctx, comment_models.CommentPayload{
		ID:        commentID,
		PostID:    postID,
		UserID:    authorID,
		Content:   "Bench comment",
		CreatedAt: now.Format(time.RFC3339),
		UpdatedAt: now.Format(time.RFC3339),
	}); err != nil {
		b.Fatalf("seed comment failed: %v", err)
	}
	if err := redis.PostComments.ZAdd(ctx, postID, float64(nowMs), strconv.FormatInt(commentID, 10)); err != nil {
		b.Fatalf("add comment to post failed: %v", err)
	}
}

func BenchmarkGetSavedPostsHandler(b *testing.B) {
	gin.SetMode(gin.TestMode)
	test.SetupTestRedisTB(b)
	_, dbCleanup := test.SetupMockDB(&testing.T{}, nil, nil)
	b.Cleanup(dbCleanup)

	seedSavedBenchData(b, 1001, 2001, 3001)
	if err := object_cache_service.AddSavedToZSET(context.Background(), 1001, 3001, float64(domain.TimeToMillis(time.Now().UTC()))); err != nil {
		b.Fatalf("seed saved zset failed: %v", err)
	}

	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("trace_id", "bench-saved-get")
		c.Set("userID", int64(1001))
		c.Next()
	})
	r.POST("/saved/get", saved_handlers.GetSavedPostsHandler)

	body := []byte(`{"limit":20,"offset":0}`)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		req := httptest.NewRequest(http.MethodPost, "/saved/get", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
		}
	}
}
