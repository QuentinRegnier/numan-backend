package comment_handlers_test

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/comment_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/comment_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/post_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func setupCommentTestRouter(callerID any) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	if callerID != nil {
		r.Use(func(c *gin.Context) {
			c.Set("userID", callerID)
			c.Next()
		})
	}
	r.POST("/comment/get", comment_handlers.GetCommentsHandler)
	r.POST("/comment/set", comment_handlers.CreateCommentHandler)
	r.PUT("/comment/update", comment_handlers.UpdateCommentHandler)
	r.DELETE("/comment/delete", comment_handlers.DeleteCommentHandler)
	return r
}

func seedCommentFixtures(t *testing.T, postID, commentID, authorID int64) {
	t.Helper()
	ctx := context.Background()
	now := domain.NowTime().UTC()
	nowMs := domain.TimeToMillis(now)

	require.NoError(t, cache_service.UpdateUserLiteInSpeedCache(ctx, lite_models.UserLiteRequest{
		ID:       authorID,
		Username: "comment_author",
		Grade:    variables.UserGradeUser,
	}))
	require.NoError(t, object_cache_service.SetPostInObjectCache(ctx, post_models.PostPayload{
		ID:           postID,
		UserID:       authorID,
		Content:      "Post parent pour commentaires",
		Visibility:   variables.PostVisibilityAll,
		CommentCount: 1,
		CreatedAt:    nowMs,
		UpdatedAt:    nowMs,
	}))
	require.NoError(t, object_cache_service.SetCommentInObjectCache(ctx, comment_models.CommentPayload{
		ID:        commentID,
		PostID:    postID,
		UserID:    authorID,
		Content:   "Commentaire initial",
		CreatedAt: now.Format(time.RFC3339),
		UpdatedAt: now.Format(time.RFC3339),
	}))
	require.NoError(t, redis.PostComments.ZAdd(ctx, postID, float64(nowMs), strconv.FormatInt(commentID, 10)))
}
