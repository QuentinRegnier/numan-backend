package like_service_test

import (
	"context"
	"database/sql/driver"
	"net/http"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/comment_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/like_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/post_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	repoRedis "github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/like_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func assertLikeBadRequest(t *testing.T, err error) {
	t.Helper()
	require.Error(t, err)
	var appErr *numan_error.AppError
	require.ErrorAs(t, err, &appErr)
	assert.Equal(t, http.StatusBadRequest, appErr.HTTPStatus)
	assert.Equal(t, numan_error.CodeInvalidPayload, appErr.Code)
}

func TestLikeServices_InvalidPayloads_NoRedisSideEffects(t *testing.T) {
	_ = test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(1))
	ctx := context.Background()

	seedPost := post_models.PostPayload{
		ID:         9100,
		UserID:     301,
		Content:    "Likeable post",
		Visibility: variables.PostVisibilityAll,
	}
	require.NoError(t, object_cache_service.SetPostInObjectCache(ctx, seedPost))

	initialKeys, err := repoRedis.ScanKeys(ctx, "*", 200)
	require.NoError(t, err)
	initialQueueKeys, err := repoRedis.ScanKeys(ctx, "request_cache:q:*", 200)
	require.NoError(t, err)

	// 1. TogglePostLike invalid payloads & invalid caller
	assertLikeBadRequest(t, like_service.TogglePostLike(ctx, 302, like_models.LikePostInput{PostID: 0, Action: "like"}))
	assertLikeBadRequest(t, like_service.TogglePostLike(ctx, 302, like_models.LikePostInput{PostID: 9100, Action: "bogus"}))
	assertLikeBadRequest(t, like_service.TogglePostLike(ctx, 0, like_models.LikePostInput{PostID: 9100, Action: "like"}))

	// 2. ToggleCommentLike invalid payloads & invalid caller
	assertLikeBadRequest(t, like_service.ToggleCommentLike(ctx, 302, like_models.LikeCommentInput{CommentID: -1, Action: "like"}))
	assertLikeBadRequest(t, like_service.ToggleCommentLike(ctx, 302, like_models.LikeCommentInput{CommentID: 10, Action: "other"}))
	assertLikeBadRequest(t, like_service.ToggleCommentLike(ctx, -3, like_models.LikeCommentInput{CommentID: 10, Action: "like"}))

	// 3. GetPostLikes invalid pagination & post_id
	_, err = like_service.GetPostLikes(ctx, like_models.GetPostLikesInput{CallerID: 302, PostID: 0})
	assertLikeBadRequest(t, err)
	_, err = like_service.GetPostLikes(ctx, like_models.GetPostLikesInput{CallerID: 302, PostID: 9100, Offset: -1})
	assertLikeBadRequest(t, err)
	_, err = like_service.GetPostLikes(ctx, like_models.GetPostLikesInput{CallerID: 302, PostID: 9100, Limit: 101})
	assertLikeBadRequest(t, err)

	// Verify zero idempotency keys, counter mutations, or queued events
	finalKeys, err := repoRedis.ScanKeys(ctx, "*", 200)
	require.NoError(t, err)
	assert.ElementsMatch(t, initialKeys, finalKeys)

	afterPost, err := object_cache_service.GetPostFromObjectCache(ctx, 9100)
	require.NoError(t, err)
	assert.Equal(t, 0, afterPost.LikeCount)

	queueKeys, err := repoRedis.ScanKeys(ctx, "request_cache:q:*", 200)
	require.NoError(t, err)
	assert.ElementsMatch(t, initialQueueKeys, queueKeys)
}

func TestLikeServices_ErrorPropagationNoDoubleWrap(t *testing.T) {
	_ = test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(1))
	ctx := context.Background()

	// 1. ToggleCommentLike rejects soft-deleted comment with 404 NotFound
	require.NoError(t, object_cache_service.SetCommentInObjectCache(ctx, comment_models.CommentPayload{
		ID:         9150,
		PostID:     9100,
		UserID:     301,
		Content:    "deleted",
		Visibility: variables.CommentVisibilitySoftDelete,
	}))
	errSoftDel := like_service.ToggleCommentLike(ctx, 302, like_models.LikeCommentInput{CommentID: 9150, Action: "like"})
	appErrSoftDel, okSoftDel := numan_error.AsAppError(errSoftDel)
	require.True(t, okSoftDel)
	assert.Equal(t, http.StatusNotFound, appErrSoftDel.HTTPStatus)
	assert.Equal(t, numan_error.CodeNotFound, appErrSoftDel.Code)

	// 2. GetPostLikes propagates L3 postgres AppError without double-wrapping
	_, cleanupDB := test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
		return nil, numan_error.New("postgres unreachable")
	}, nil)
	defer cleanupDB()
	_, errL3 := like_service.GetPostLikes(ctx, like_models.GetPostLikesInput{CallerID: 302, PostID: 99999, Limit: 10})
	appErrL3, okL3 := numan_error.AsAppError(errL3)
	require.True(t, okL3)
	assert.Equal(t, http.StatusInternalServerError, appErrL3.HTTPStatus)
	assert.Equal(t, numan_error.CodeDatabaseError, appErrL3.Code)
	nestedL3, innerIsAppErr := numan_error.AsAppError(appErrL3.Unwrap())
	assert.Nil(t, nestedL3)
	assert.False(t, innerIsAppErr, "L3 AppError must not be double-wrapped")
}
