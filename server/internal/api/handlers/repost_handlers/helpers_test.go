package repost_handlers_test

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/repost_handlers"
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

func setupRepostTestRouter(callerID any) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	if callerID != nil {
		r.Use(func(c *gin.Context) {
			c.Set("userID", callerID)
			c.Next()
		})
	}
	r.POST("/repost/set", repost_handlers.CreateRepostHandler)
	r.POST("/repost/delete", repost_handlers.DeleteRepostHandler)
	r.POST("/repost/user/get", repost_handlers.GetUserRepostsHandler)
	return r
}

func seedRepostFixtures(t testing.TB, postID, authorID, reposterID int64) {
	t.Helper()
	ctx := context.Background()
	now := domain.NowTime().UTC()
	nowMs := domain.TimeToMillis(now)

	require.NoError(t, cache_service.UpdateUserLiteInSpeedCache(ctx, lite_models.UserLiteRequest{ID: authorID, Username: "author_r", Grade: variables.UserGradeUser, TrustScore: 0.90}))
	require.NoError(t, cache_service.UpdateUserLiteInSpeedCache(ctx, lite_models.UserLiteRequest{ID: reposterID, Username: "reposter_r", Grade: variables.UserGradeUser, TrustScore: 0.90}))
	require.NoError(t, object_cache_service.SetPostInObjectCache(ctx, post_models.PostPayload{
		ID: postID, UserID: authorID, Content: "Post à reposter", Visibility: variables.PostVisibilityAll, CommentCount: 1, CreatedAt: nowMs, UpdatedAt: nowMs,
	}))
	require.NoError(t, object_cache_service.SetCommentInObjectCache(ctx, comment_models.CommentPayload{
		ID: postID*10 + 1, PostID: postID, UserID: authorID, Content: "Comment",
		CreatedAt: now.Format(time.RFC3339), UpdatedAt: now.Format(time.RFC3339),
	}))
	require.NoError(t, redis.PostComments.ZAdd(ctx, postID, float64(nowMs), strconv.FormatInt(postID*10+1, 10)))
}
