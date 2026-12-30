package comment_service_test

import (
	"context"
	"database/sql/driver"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/comment_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/post_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	repoRedis "github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/comment_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func assertBadRequest(t *testing.T, err error) {
	t.Helper()
	require.Error(t, err)
	var appErr *numan_error.AppError
	require.ErrorAs(t, err, &appErr)
	assert.Equal(t, http.StatusBadRequest, appErr.HTTPStatus)
	assert.Equal(t, numan_error.CodeInvalidPayload, appErr.Code)
}

func TestCommentServices_InvalidPayloads_NoRedisSideEffects(t *testing.T) {
	_ = test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(1))
	ctx := context.Background()

	seedPost := post_models.PostPayload{
		ID:         8001,
		UserID:     201,
		Content:    "Parent post",
		Visibility: variables.PostVisibilityAll,
	}
	require.NoError(t, object_cache_service.SetPostInObjectCache(ctx, seedPost))

	initialKeys, err := repoRedis.ScanKeys(ctx, "*", 200)
	require.NoError(t, err)

	// 1. CreateComment invalid cases
	assertBadRequest(t, comment_service.CreateComment(ctx, 202, comment_models.CreateCommentInput{
		PostID:  0,
		Content: "Valid content",
	}))
	assertBadRequest(t, comment_service.CreateComment(ctx, 202, comment_models.CreateCommentInput{
		PostID:  8001,
		Content: "   ",
	}))
	assertBadRequest(t, comment_service.CreateComment(ctx, 202, comment_models.CreateCommentInput{
		PostID:  8001,
		Content: strings.Repeat("a", 2201),
	}))
	// Invalid callerID rejected by CommentPayload.Validate() before touching L1 ZSET or EnqueueDB
	assertBadRequest(t, comment_service.CreateComment(ctx, 0, comment_models.CreateCommentInput{
		PostID:  8001,
		Content: "Valid content",
	}))

	// 2. UpdateComment invalid cases
	assertBadRequest(t, comment_service.UpdateComment(ctx, 202, comment_models.UpdateCommentInput{
		CommentID: 0,
		Content:   "Updated",
	}))
	assertBadRequest(t, comment_service.UpdateComment(ctx, 202, comment_models.UpdateCommentInput{
		CommentID: 123,
		Content:   strings.Repeat("é", 2201),
	}))

	// 3. DeleteComment invalid cases
	assertBadRequest(t, comment_service.DeleteComment(ctx, 202, comment_models.DeleteCommentInput{
		CommentID: -1,
	}))

	// 4. GetComments invalid cases
	_, err = comment_service.GetComments(ctx, 202, comment_models.GetCommentsInput{PostID: 0})
	assertBadRequest(t, err)
	_, err = comment_service.GetComments(ctx, 202, comment_models.GetCommentsInput{PostID: 8001, Offset: -1})
	assertBadRequest(t, err)
	_, err = comment_service.GetComments(ctx, 202, comment_models.GetCommentsInput{PostID: 8001, Limit: 101})
	assertBadRequest(t, err)

	// Ensure zero Redis side effects occurred
	finalKeys, err := repoRedis.ScanKeys(ctx, "*", 200)
	require.NoError(t, err)
	assert.ElementsMatch(t, initialKeys, finalKeys)

	afterPost, err := object_cache_service.GetPostFromObjectCache(ctx, 8001)
	require.NoError(t, err)
	assert.Equal(t, 0, afterPost.CommentCount)

	queueKeys, err := repoRedis.ScanKeys(ctx, "request_cache:q:*", 200)
	require.NoError(t, err)
	assert.Empty(t, queueKeys)
}

func TestCreateComment_ValidInput_UpdatesCacheAndEnqueues(t *testing.T) {
	_ = test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(1))
	ctx := context.Background()

	seedPost := post_models.PostPayload{
		ID:         8002,
		UserID:     201,
		Content:    "Parent post",
		Visibility: variables.PostVisibilityAll,
	}
	require.NoError(t, cache_service.MarkUserOnline(ctx, 201))
	require.NoError(t, object_cache_service.SetPostInObjectCache(ctx, seedPost))

	err := comment_service.CreateComment(ctx, 202, comment_models.CreateCommentInput{
		PostID:  8002,
		Content: "Très bon post !",
	})
	require.NoError(t, err)

	afterPost, err := object_cache_service.GetPostFromObjectCache(ctx, 8002)
	require.NoError(t, err)
	assert.Equal(t, 1, afterPost.CommentCount)

	queueKeys, err := repoRedis.ScanKeys(ctx, "request_cache:q:*", 200)
	require.NoError(t, err)
	assert.NotEmpty(t, queueKeys)

	require.Eventually(t, func() bool {
		n, errCard := repoRedis.NotificationsZSet.ZCard(ctx, 201)
		return errCard == nil && n >= 1
	}, 2*time.Second, 5*time.Millisecond)
	time.Sleep(20 * time.Millisecond)
}

func TestCommentServices_ErrorPropagationNoDoubleWrap(t *testing.T) {
	fakeRedis := test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(1))
	ctx := context.Background()

	seedPost := post_models.PostPayload{
		ID:         8010,
		UserID:     201,
		Content:    "Parent post",
		Visibility: variables.PostVisibilityAll,
	}
	require.NoError(t, object_cache_service.SetPostInObjectCache(ctx, seedPost))

	nowStr := domain.NowTime().Format(time.RFC3339)
	seedComment := comment_models.CommentPayload{
		ID:         8110,
		PostID:     8010,
		UserID:     202,
		Content:    "Original comment",
		Visibility: 0,
		CreatedAt:  nowStr,
		UpdatedAt:  nowStr,
	}
	require.NoError(t, object_cache_service.SetCommentInObjectCache(ctx, seedComment))

	// 1. CreateComment propagates EnqueueDB AppError without double-wrapping
	fakeRedis.SetFailCmd("RPUSH", numan_error.New("queue down"))
	errCreate := comment_service.CreateComment(ctx, 202, comment_models.CreateCommentInput{
		PostID:  8010,
		Content: "New comment",
	})
	fakeRedis.SetFailCmd("RPUSH", nil)
	appErrCreate, okCreate := numan_error.AsAppError(errCreate)
	require.True(t, okCreate)
	assert.Equal(t, http.StatusInternalServerError, appErrCreate.HTTPStatus)
	assert.Equal(t, numan_error.CodeInternalError, appErrCreate.Code)
	nestedCreate, innerCreate := numan_error.AsAppError(appErrCreate.Unwrap())
	assert.Nil(t, nestedCreate)
	assert.False(t, innerCreate, "CreateComment must not double-wrap EnqueueDB AppError")

	// 2. UpdateComment propagates EnqueueDB AppError without double-wrapping
	fakeRedis.SetFailCmd("RPUSH", numan_error.New("queue down"))
	errUpd := comment_service.UpdateComment(ctx, 202, comment_models.UpdateCommentInput{
		CommentID: 8110,
		Content:   "Edited comment",
	})
	fakeRedis.SetFailCmd("RPUSH", nil)
	appErrUpd, okUpd := numan_error.AsAppError(errUpd)
	require.True(t, okUpd)
	assert.Equal(t, http.StatusInternalServerError, appErrUpd.HTTPStatus)
	assert.Equal(t, numan_error.CodeInternalError, appErrUpd.Code)
	nestedUpd, innerUpd := numan_error.AsAppError(appErrUpd.Unwrap())
	assert.Nil(t, nestedUpd)
	assert.False(t, innerUpd, "UpdateComment must not double-wrap EnqueueDB AppError")

	// 3. DeleteComment propagates EnqueueDB AppError without double-wrapping
	fakeRedis.SetFailCmd("RPUSH", numan_error.New("queue down"))
	errDel := comment_service.DeleteComment(ctx, 202, comment_models.DeleteCommentInput{CommentID: 8110})
	fakeRedis.SetFailCmd("RPUSH", nil)
	appErrDel, okDel := numan_error.AsAppError(errDel)
	require.True(t, okDel)
	assert.Equal(t, http.StatusInternalServerError, appErrDel.HTTPStatus)
	assert.Equal(t, numan_error.CodeInternalError, appErrDel.Code)
	nestedDel, innerDel := numan_error.AsAppError(appErrDel.Unwrap())
	assert.Nil(t, nestedDel)
	assert.False(t, innerDel, "DeleteComment must not double-wrap EnqueueDB AppError")

	// 4. GetComments short-circuits on CommentCount == 0 without hitting L2/L3 (NL-2),
	// and propagates L3 Postgres CodeDatabaseError without double-wrapping when CommentCount > 0.
	require.NoError(t, object_cache_service.SetPostInObjectCache(ctx, post_models.PostPayload{
		ID:           8019,
		UserID:       201,
		Content:      "Post with zero comments",
		Visibility:   variables.PostVisibilityAll,
		CommentCount: 0,
	}))
	require.NoError(t, object_cache_service.SetPostInObjectCache(ctx, post_models.PostPayload{
		ID:           8020,
		UserID:       201,
		Content:      "Post without cached comments",
		Visibility:   variables.PostVisibilityAll,
		CommentCount: 3,
	}))
	_, cleanupDB := test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
		return nil, numan_error.New("postgres down")
	}, nil)
	defer cleanupDB()
	zeroOut, errZero := comment_service.GetComments(ctx, 202, comment_models.GetCommentsInput{
		PostID: 8019,
		Limit:  10,
	})
	require.NoError(t, errZero, "GetComments must short-circuit cleanly when post.CommentCount == 0")
	assert.Empty(t, zeroOut)
	_, errL3 := comment_service.GetComments(ctx, 202, comment_models.GetCommentsInput{
		PostID: 8020,
		Limit:  10,
	})
	appErrL3, okL3 := numan_error.AsAppError(errL3)
	require.True(t, okL3)
	assert.Equal(t, http.StatusInternalServerError, appErrL3.HTTPStatus)
	assert.Equal(t, numan_error.CodeDatabaseError, appErrL3.Code)
	nestedL3, innerL3 := numan_error.AsAppError(appErrL3.Unwrap())
	assert.Nil(t, nestedL3)
	assert.False(t, innerL3, "GetComments must not double-wrap L3 AppError")
}
