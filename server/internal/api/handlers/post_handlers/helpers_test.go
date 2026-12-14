package post_handlers_test

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/post_handlers"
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

func setupPostTestRouter(callerID any) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	if callerID != nil {
		r.Use(func(c *gin.Context) {
			c.Set("userID", callerID)
			c.Next()
		})
	}
	r.POST("/posts/get", post_handlers.GetPostHandler)
	r.POST("/posts/user/get", post_handlers.GetUserPostsHandler)
	r.POST("/posts/set", post_handlers.CreatePostHandler)
	r.PUT("/posts/update", post_handlers.UpdatePostHandler)
	r.DELETE("/posts/delete", post_handlers.DeletePostHandler)
	return r
}

func seedPostL1(t testing.TB, postID, authorID int64) {
	t.Helper()
	ctx := context.Background()
	now := domain.NowTime().UTC()
	nowMs := domain.TimeToMillis(now)

	require.NoError(t, cache_service.UpdateUserLiteInSpeedCache(ctx, lite_models.UserLiteRequest{
		ID: authorID, Username: "post_author", Grade: variables.UserGradeUser, TrustScore: 0.90,
	}))
	require.NoError(t, object_cache_service.SetPostInObjectCache(ctx, post_models.PostPayload{
		ID: postID, UserID: authorID, Content: "Publication de test #golang", Hashtags: []string{"golang"},
		Visibility: variables.PostVisibilityAll, CommentCount: 1, Lang: variables.LangFR, CreatedAt: nowMs, UpdatedAt: nowMs,
	}))
	require.NoError(t, object_cache_service.SetCommentInObjectCache(ctx, comment_models.CommentPayload{
		ID: postID*10 + 1, PostID: postID, UserID: authorID, Content: "Premier commentaire",
		CreatedAt: now.Format(time.RFC3339), UpdatedAt: now.Format(time.RFC3339),
	}))
	require.NoError(t, redis.PostComments.ZAdd(ctx, postID, float64(nowMs), strconv.FormatInt(postID*10+1, 10)))
	require.NoError(t, redis.UserTimeline.ZAdd(ctx, authorID, float64(nowMs), strconv.FormatInt(postID, 10)))
	require.NoError(t, redis.UserRepostsIndex.ZAdd(ctx, authorID, 0, variables.UserRepostsEmptyMarker))
}
