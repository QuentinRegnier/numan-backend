package post_service_test

import (
	"context"
	"database/sql/driver"
	"net/http"
	"strings"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/post_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	repoRedis "github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/post_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func assertServiceBadRequest(t *testing.T, err error) {
	t.Helper()
	require.Error(t, err)
	var appErr *numan_error.AppError
	require.ErrorAs(t, err, &appErr)
	assert.Equal(t, http.StatusBadRequest, appErr.HTTPStatus)
	assert.Equal(t, numan_error.CodeInvalidPayload, appErr.Code)
}

func TestPostServices_InvalidPayloads_NoRedisSideEffects(t *testing.T) {
	_ = test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(1))
	ctx := context.Background()

	// Seed an existing post to verify UpdatePost/DeletePost also reject invalid inputs before touching it.
	seedPost := post_models.PostPayload{
		ID:         7001,
		UserID:     101,
		Content:    "Original post",
		MediaIDs:   []int64{501},
		Visibility: variables.PostVisibilityAll,
	}
	require.NoError(t, object_cache_service.SetPostInObjectCache(ctx, seedPost))

	initialKeys, err := repoRedis.ScanKeys(ctx, "*", 200)
	require.NoError(t, err)

	// 1. CreatePost invalid cases (missing media, content > 2200 runes, invalid hashtag, invalid visibility, bad media ID)
	_, err = post_service.CreatePost(ctx, 101, post_models.CreatePostInput{
		Content:    "No media",
		Visibility: variables.PostVisibilityAll,
	})
	assertServiceBadRequest(t, err)

	_, err = post_service.CreatePost(ctx, 101, post_models.CreatePostInput{
		Content:    strings.Repeat("é", 2201),
		MediaIDs:   []int64{501},
		Visibility: variables.PostVisibilityAll,
	})
	assertServiceBadRequest(t, err)

	_, err = post_service.CreatePost(ctx, 101, post_models.CreatePostInput{
		Content:    "Invalid media ID",
		MediaIDs:   []int64{-1},
		Visibility: variables.PostVisibilityAll,
	})
	assertServiceBadRequest(t, err)

	// Invalid callerID triggers PostPayload.Validate() failure only AFTER media activation would fail if media existed,
	// so testing callerID <= 0 cleanly verifies no crash and no Redis enqueueing without seeded media.
	_, err = post_service.CreatePost(ctx, 0, post_models.CreatePostInput{
		Content:    "Valid payload invalid caller",
		MediaIDs:   []int64{501},
		Visibility: variables.PostVisibilityAll,
	})
	require.Error(t, err)

	// 2. UpdatePost invalid cases
	err = post_service.UpdatePost(ctx, 101, post_models.UpdatePostInput{
		PostID:     0,
		Content:    "Update",
		Visibility: variables.PostVisibilityAll,
	})
	assertServiceBadRequest(t, err)

	err = post_service.UpdatePost(ctx, 101, post_models.UpdatePostInput{
		PostID:     7001,
		Content:    strings.Repeat("a", 2201),
		Visibility: variables.PostVisibilityAll,
	})
	assertServiceBadRequest(t, err)

	// 3. DeletePost invalid case
	err = post_service.DeletePost(ctx, 101, post_models.DeletePostInput{PostID: -10})
	assertServiceBadRequest(t, err)

	// 4. GetPosts invalid cases
	_, err = post_service.GetPosts(ctx, 101, post_models.GetPostInput{PostIDs: nil})
	assertServiceBadRequest(t, err)

	_, err = post_service.GetPosts(ctx, 101, post_models.GetPostInput{PostIDs: []int64{7001, 0}})
	assertServiceBadRequest(t, err)

	// 5. GetUserPosts invalid cases
	_, err = post_service.GetUserPosts(ctx, 101, post_models.GetUserPostsInput{TargetUserID: 0})
	assertServiceBadRequest(t, err)

	_, err = post_service.GetUserPosts(ctx, 101, post_models.GetUserPostsInput{TargetUserID: 101, Limit: 101})
	assertServiceBadRequest(t, err)

	_, err = post_service.GetUserPosts(ctx, 101, post_models.GetUserPostsInput{TargetUserID: 101, Offset: -1})
	assertServiceBadRequest(t, err)

	// Verify seedPost wasn't modified and no queues or extra keys were created
	finalKeys, err := repoRedis.ScanKeys(ctx, "*", 200)
	require.NoError(t, err)
	assert.ElementsMatch(t, initialKeys, finalKeys)

	afterSeed, err := object_cache_service.GetPostFromObjectCache(ctx, 7001)
	require.NoError(t, err)
	assert.Equal(t, "Original post", afterSeed.Content)
	assert.Equal(t, variables.PostVisibilityAll, afterSeed.Visibility)

	queueKeys, err := repoRedis.ScanKeys(ctx, "request_cache:q:*", 200)
	require.NoError(t, err)
	assert.Empty(t, queueKeys)
}

func TestPostServices_ErrorPropagationNoDoubleWrap(t *testing.T) {
	fakeRedis := test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(1))
	ctx := context.Background()

	seedPost := post_models.PostPayload{
		ID:         7010,
		UserID:     101,
		Content:    "Owned post",
		MediaIDs:   []int64{510},
		Visibility: variables.PostVisibilityAll,
	}
	require.NoError(t, object_cache_service.SetPostInObjectCache(ctx, seedPost))

	// 1. UpdatePost propagates 403 Forbidden from LeftPost without masking it as 500 or double-wrapping
	errForbidden := post_service.UpdatePost(ctx, 999, post_models.UpdatePostInput{
		PostID:     7010,
		Content:    "Unauthorized edit",
		Visibility: variables.PostVisibilityAll,
	})
	appErrForb, okForb := numan_error.AsAppError(errForbidden)
	require.True(t, okForb)
	assert.Equal(t, http.StatusForbidden, appErrForb.HTTPStatus)
	assert.Equal(t, numan_error.CodeForbidden, appErrForb.Code)
	nestedForb, innerForb := numan_error.AsAppError(appErrForb.Unwrap())
	assert.Nil(t, nestedForb)
	assert.False(t, innerForb, "LeftPost Forbidden AppError must not be double-wrapped")

	// 2. UpdatePost propagates EnqueueDB AppError without double-wrapping
	fakeRedis.SetFailCmd("RPUSH", numan_error.New("queue down"))
	errUpdQueue := post_service.UpdatePost(ctx, 101, post_models.UpdatePostInput{
		PostID:     7010,
		Content:    "Valid edit",
		Visibility: variables.PostVisibilityAll,
	})
	fakeRedis.SetFailCmd("RPUSH", nil)
	appErrUpd, okUpd := numan_error.AsAppError(errUpdQueue)
	require.True(t, okUpd)
	assert.Equal(t, http.StatusInternalServerError, appErrUpd.HTTPStatus)
	assert.Equal(t, numan_error.CodeInternalError, appErrUpd.Code)
	nestedUpd, innerUpd := numan_error.AsAppError(appErrUpd.Unwrap())
	assert.Nil(t, nestedUpd)
	assert.False(t, innerUpd, "EnqueueDB AppError must not be double-wrapped in UpdatePost")

	// 3. DeletePost propagates EnqueueDB AppError without double-wrapping
	fakeRedis.SetFailCmd("RPUSH", numan_error.New("queue down"))
	errDelQueue := post_service.DeletePost(ctx, 101, post_models.DeletePostInput{PostID: 7010})
	fakeRedis.SetFailCmd("RPUSH", nil)
	appErrDel, okDel := numan_error.AsAppError(errDelQueue)
	require.True(t, okDel)
	assert.Equal(t, http.StatusInternalServerError, appErrDel.HTTPStatus)
	assert.Equal(t, numan_error.CodeInternalError, appErrDel.Code)
	nestedDel, innerDel := numan_error.AsAppError(appErrDel.Unwrap())
	assert.Nil(t, nestedDel)
	assert.False(t, innerDel, "EnqueueDB AppError must not be double-wrapped in DeletePost")

	// 4. GetUserPosts propagates L3 Postgres CodeDatabaseError without double-wrapping
	_, cleanupDB := test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
		return nil, numan_error.New("postgres down")
	}, nil)
	defer cleanupDB()
	_, errL3 := post_service.GetUserPosts(ctx, 101, post_models.GetUserPostsInput{
		TargetUserID: 5555,
		Force:        true,
		Limit:        10,
	})
	appErrL3, okL3 := numan_error.AsAppError(errL3)
	require.True(t, okL3)
	assert.Equal(t, http.StatusInternalServerError, appErrL3.HTTPStatus)
	assert.Equal(t, numan_error.CodeDatabaseError, appErrL3.Code)
	nestedL3, innerL3 := numan_error.AsAppError(appErrL3.Unwrap())
	assert.Nil(t, nestedL3)
	assert.False(t, innerL3, "L3 AppError must not be double-wrapped in GetUserPosts")
}
