package moderation_service

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"net/http"
	"strings"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/moderation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/post_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestReviewQuarantineMedia_ApproveAndReject(t *testing.T) {
	_ = test.SetupTestRedis(t)
	ctx := context.Background()
	now := domain.NowMillis()

	// Seed moderator (Grade 3) and normal user (Grade 0)
	require.NoError(t, redis.UsersLite.SetObject(ctx, 99, lite_models.UserLiteRequest{ID: 99, Username: "mod", Grade: variables.UserGradeModerator, TrustScore: 0.95}))
	require.NoError(t, redis.UsersLite.SetObject(ctx, 10, lite_models.UserLiteRequest{ID: 10, Username: "user", Grade: variables.UserGradeUser, TrustScore: 0.20}))

	// Non-moderator rejected with 403 Forbidden
	_, errForbidden := ReviewQuarantineMedia(ctx, 10, moderation_models.ReviewQuarantineInput{
		MediaID:  50,
		Decision: "approve",
	})
	require.Error(t, errForbidden)

	// Setup Postgres mock for media 50 (visibility = 2 quarantine)
	test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
		if strings.Contains(query, "content.get_media") {
			return test.NewMockRows(
				[]string{"id", "owner_id", "blob_id", "storage_path", "visibility", "created_at", "updated_at"},
				[][]driver.Value{{int64(50), int64(10), int64(0), "uploads/pic.avif", int64(2), now, now}},
			), nil
		}
		return test.NewMockRows([]string{}, nil), nil
	}, nil)

	out, err := ReviewQuarantineMedia(ctx, 99, moderation_models.ReviewQuarantineInput{
		MediaID:  50,
		Decision: "approve",
		Reason:   "Photo conforme",
	})
	require.NoError(t, err)
	assert.Equal(t, variables.MediaVisibilityPublic, out.NewVisibility)
	assert.Equal(t, variables.TrustEventQuarantineApproved, out.TrustEvent)
}

func TestReviewQuarantineMedia_NoDoubleWrapping(t *testing.T) {
	_ = test.SetupTestRedis(t)
	ctx := context.Background()

	require.NoError(t, redis.UsersLite.SetObject(ctx, 99, lite_models.UserLiteRequest{ID: 99, Username: "mod", Grade: variables.UserGradeModerator, TrustScore: 0.95}))

	test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
		return nil, sql.ErrNoRows
	}, nil)

	// 1. Media not found in Postgres -> propagates AppError without double-wrapping
	_, errNotFound := ReviewQuarantineMedia(ctx, 99, moderation_models.ReviewQuarantineInput{
		MediaID:  404,
		Decision: "approve",
	})
	appErr, ok := numan_error.AsAppError(errNotFound)
	require.True(t, ok)
	assert.Equal(t, http.StatusNotFound, appErr.HTTPStatus)
	assert.Equal(t, numan_error.CodeNotFound, appErr.Code)
	nestedErr, nested := numan_error.AsAppError(appErr.Err)
	assert.False(t, nested, "AppError must not wrap another AppError")
	assert.Nil(t, nestedErr)

	// 2. Unknown caller -> Forbidden without double-wrapping AppError from GetUserLite
	_, errUnknownCaller := ReviewQuarantineMedia(ctx, 77777, moderation_models.ReviewQuarantineInput{
		MediaID:  404,
		Decision: "approve",
	})
	forbiddenErr, okForbidden := numan_error.AsAppError(errUnknownCaller)
	require.True(t, okForbidden)
	assert.Equal(t, http.StatusForbidden, forbiddenErr.HTTPStatus)
	assert.Equal(t, numan_error.CodeForbidden, forbiddenErr.Code)
	nestedForbiddenErr, nestedForbidden := numan_error.AsAppError(forbiddenErr.Err)
	assert.False(t, nestedForbidden, "Forbidden AppError must not wrap another AppError")
	assert.Nil(t, nestedForbiddenErr)
}

func TestApplyPreventiveShadowbanToPost(t *testing.T) {
	_ = test.SetupTestRedis(t)
	ctx := context.Background()

	postID := int64(888)
	authorID := int64(999)

	post := post_models.PostPayload{
		ID:         postID,
		UserID:     authorID,
		Content:    "Flagged post",
		Visibility: variables.PostVisibilityAll,
	}
	require.NoError(t, object_cache_service.SetPostInObjectCache(ctx, post))

	ApplyPreventiveShadowbanToPost(ctx, postID)

	updated, err := object_cache_service.GetPostFromObjectCache(ctx, postID)
	require.NoError(t, err)
	assert.Equal(t, variables.PostVisibilityQuarantine, updated.Visibility)
}
