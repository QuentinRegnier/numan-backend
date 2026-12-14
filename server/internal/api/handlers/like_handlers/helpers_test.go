package like_handlers_test

import (
	"context"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/like_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/comment_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/post_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func setupLikeTestRouter(callerID any) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	if callerID != nil {
		r.Use(func(c *gin.Context) {
			c.Set("userID", callerID)
			c.Next()
		})
	}
	r.POST("/like/post/set", like_handlers.LikePostHandler)
	r.POST("/like/post/get", like_handlers.GetPostLikesHandler)
	r.POST("/like/comment/set", like_handlers.LikeCommentHandler)
	return r
}

func seedLikeFixtures(t testing.TB, postID, commentID, authorID int64) {
	t.Helper()
	ctx := context.Background()
	now := domain.NowTime().UTC()
	nowMs := domain.TimeToMillis(now)

	require.NoError(t, cache_service.UpdateUserLiteInSpeedCache(ctx, lite_models.UserLiteRequest{
		ID: authorID, Username: "like_author", Grade: variables.UserGradeUser, TrustScore: 0.85,
	}))
	require.NoError(t, object_cache_service.SetPostInObjectCache(ctx, post_models.PostPayload{
		ID: postID, UserID: authorID, Content: "Post à liker", Visibility: variables.PostVisibilityAll, CreatedAt: nowMs, UpdatedAt: nowMs,
	}))
	require.NoError(t, object_cache_service.SetCommentInObjectCache(ctx, comment_models.CommentPayload{
		ID: commentID, PostID: postID, UserID: authorID, Content: "Commentaire à liker",
		CreatedAt: now.Format(time.RFC3339), UpdatedAt: now.Format(time.RFC3339),
	}))
}
