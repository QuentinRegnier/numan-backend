package like_handlers_benchmark_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/like_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/comment_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/like_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func BenchmarkLikeCommentHandler(b *testing.B) {
	gin.SetMode(gin.TestMode)
	_ = test.SetupTestRedisTB(b)
	require.NoError(b, pkg.InitSnowflake(1))
	ctx := context.Background()
	now := domain.NowTime().UTC()
	require.NoError(b, object_cache_service.SetCommentInObjectCache(ctx, comment_models.CommentPayload{
		ID: 6101, PostID: 5101, UserID: 1001, Content: "Comment bench",
		CreatedAt: now.Format(time.RFC3339), UpdatedAt: now.Format(time.RFC3339),
	}))

	r := gin.New()
	r.POST("/like/comment/set", func(c *gin.Context) {
		c.Set("userID", int64(1001))
		like_handlers.LikeCommentHandler(c)
	})
	payload, _ := json.Marshal(like_models.LikeCommentInput{CommentID: 6101, Action: "like"})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		req := httptest.NewRequest(http.MethodPost, "/like/comment/set", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
		}
	}
}

// BenchmarkLikeCommentHandler_Toggle alterne "like" et "unlike" pour mesurer le chemin complet
// (mise à jour L1 + ZSET + EnqueueDB) et pas uniquement le rejet d'idempotence.
func BenchmarkLikeCommentHandler_Toggle(b *testing.B) {
	gin.SetMode(gin.TestMode)
	_ = test.SetupTestRedisTB(b)
	require.NoError(b, pkg.InitSnowflake(1))
	ctx := context.Background()
	now := domain.NowTime().UTC()
	require.NoError(b, object_cache_service.SetCommentInObjectCache(ctx, comment_models.CommentPayload{
		ID: 6101, PostID: 5101, UserID: 1001, Content: "Comment bench",
		CreatedAt: now.Format(time.RFC3339), UpdatedAt: now.Format(time.RFC3339),
	}))

	r := gin.New()
	r.POST("/like/comment/set", func(c *gin.Context) {
		c.Set("userID", int64(1001))
		like_handlers.LikeCommentHandler(c)
	})
	payloadLike, _ := json.Marshal(like_models.LikeCommentInput{CommentID: 6101, Action: "like"})
	payloadUnlike, _ := json.Marshal(like_models.LikeCommentInput{CommentID: 6101, Action: "unlike"})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		p := payloadLike
		if i%2 == 1 {
			p = payloadUnlike
		}
		req := httptest.NewRequest(http.MethodPost, "/like/comment/set", bytes.NewReader(p))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
		}
	}
}
