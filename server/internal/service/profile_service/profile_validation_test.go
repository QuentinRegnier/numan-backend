package profile_service_test

import (
	"context"
	"database/sql/driver"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/auth_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/post_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/profile_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/user_settings_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	repoRedis "github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/profile_service"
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

func assertProfileAppErrorNotDoubleWrapped(t *testing.T, err error, expectedStatus int, expectedCode string) {
	t.Helper()
	require.Error(t, err)
	appErr, ok := numan_error.AsAppError(err)
	require.True(t, ok, "expected *numan_error.AppError, got %T", err)
	assert.Equal(t, expectedStatus, appErr.HTTPStatus)
	assert.Equal(t, expectedCode, appErr.Code)
	if appErr.Unwrap() != nil {
		innerAppErr, innerIsAppErr := numan_error.AsAppError(appErr.Unwrap())
		assert.False(t, innerIsAppErr, "AppError must never double-wrap another AppError: %v", innerAppErr)
	}
}

func TestGetProfile_InvalidPayloads_NoRedisSideEffects(t *testing.T) {
	_ = test.SetupTestRedis(t)
	ctx := context.Background()

	initialKeys, err := repoRedis.ScanKeys(ctx, "*", 200)
	require.NoError(t, err)

	_, err = profile_service.GetProfile(ctx, 0, profile_models.GetProfileInput{})
	assertBadRequest(t, err)

	_, err = profile_service.GetProfile(ctx, 1, profile_models.GetProfileInput{TargetID: -5})
	assertBadRequest(t, err)

	_, err = profile_service.GetProfile(ctx, 1, profile_models.GetProfileInput{Limit: -1})
	assertBadRequest(t, err)

	_, err = profile_service.GetProfile(ctx, 1, profile_models.GetProfileInput{Limit: 51})
	assertBadRequest(t, err)

	_, err = profile_service.GetProfile(ctx, 1, profile_models.GetProfileInput{Offset: -1})
	assertBadRequest(t, err)

	finalKeys, err := repoRedis.ScanKeys(ctx, "*", 200)
	require.NoError(t, err)
	assert.ElementsMatch(t, initialKeys, finalKeys)
}

func TestGetProfile_SecurityAndErrorPropagation(t *testing.T) {
	ctx := context.Background()

	t.Run("blocked target returns shadow 404 without DB query", func(t *testing.T) {
		test.SetupTestRedis(t)
		// RelationTargetToViewer is looked up as SpeedRelations.HGet(ctx, callerID, targetID)
		require.NoError(t, repoRedis.SpeedRelations.HSet(ctx, int64(20), "10", variables.RelationStateNone))
		require.NoError(t, repoRedis.SpeedRelations.HSet(ctx, int64(10), "20", variables.RelationStateBlocked))

		_, err := profile_service.GetProfile(ctx, 10, profile_models.GetProfileInput{TargetID: 20})
		assertProfileAppErrorNotDoubleWrapped(t, err, http.StatusNotFound, numan_error.CodeNotFound)
	})

	t.Run("friends-only profile rejects non-friend with 403", func(t *testing.T) {
		test.SetupTestRedis(t)
		require.NoError(t, repoRedis.SpeedRelations.HSet(ctx, int64(30), "10", variables.RelationStateNone))
		require.NoError(t, repoRedis.SpeedRelations.HSet(ctx, int64(10), "30", variables.RelationStateNone))
		require.NoError(t, object_cache_service.SetUserSettings(ctx, user_settings_models.UserSettingsPayload{
			ID:     30,
			UserID: 30,
			Privacy: user_settings_models.PrivacySettings{
				ProfileVisibility: variables.ProfileVisibilityFriends,
			},
		}))

		_, err := profile_service.GetProfile(ctx, 10, profile_models.GetProfileInput{TargetID: 30})
		assertProfileAppErrorNotDoubleWrapped(t, err, http.StatusForbidden, numan_error.CodeForbidden)
	})

	t.Run("L3 FuncLoadUser error propagates CodeDatabaseError without double-wrapping", func(t *testing.T) {
		test.SetupTestRedis(t)
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return nil, numan_error.New("simulated pg error")
		}, nil)

		_, err := profile_service.GetProfile(ctx, 10, profile_models.GetProfileInput{})
		assertProfileAppErrorNotDoubleWrapped(t, err, http.StatusInternalServerError, numan_error.CodeDatabaseError)
	})

	t.Run("overlapped combined interactions query populates LikedPostIDs and SavedPostIDs", func(t *testing.T) {
		test.SetupTestRedis(t)
		nowMs := domain.NowMillis()
		require.NoError(t, cache_service.SetUserAuthInCache(ctx, auth_models.UserPayload{
			ID: 55, Username: "bob", Email: "bob@numan.app", PasswordHash: "hash", CreatedAt: nowMs, UpdatedAt: nowMs,
		}))
		require.NoError(t, object_cache_service.SetUserSettings(ctx, user_settings_models.UserSettingsPayload{
			ID: 55, UserID: 55, CreatedAt: nowMs, UpdatedAt: nowMs,
		}))
		require.NoError(t, object_cache_service.SetPostInObjectCache(ctx, post_models.PostPayload{
			ID: 701, UserID: 55, Content: "Post 1", Visibility: variables.PostVisibilityAll, CreatedAt: nowMs, UpdatedAt: nowMs,
		}))
		require.NoError(t, object_cache_service.SetPostInObjectCache(ctx, post_models.PostPayload{
			ID: 702, UserID: 55, Content: "Post 2", Visibility: variables.PostVisibilityAll, CreatedAt: nowMs - 1000, UpdatedAt: nowMs - 1000,
		}))
		require.NoError(t, repoRedis.UserTimeline.ZAdd(ctx, int64(55), float64(nowMs), strconv.FormatInt(701, 10)))
		require.NoError(t, repoRedis.UserTimeline.ZAdd(ctx, int64(55), float64(nowMs-1000), strconv.FormatInt(702, 10)))

		_, cleanup := test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			if strings.Contains(query, "func_check_user_post_interactions_batch") {
				return test.NewMockRows(
					[]string{"kind", "post_id"},
					[][]driver.Value{
						{int64(0), int64(701)},
						{int64(1), int64(702)},
					},
				), nil
			}
			return test.NewMockRows([]string{"id"}, nil), nil
		}, nil)
		defer cleanup()

		out, err := profile_service.GetProfile(ctx, 55, profile_models.GetProfileInput{TargetID: 55, Limit: 2})
		require.NoError(t, err)
		assert.Equal(t, []int64{701}, out.LikedPostIDs)
		assert.Equal(t, []int64{702}, out.SavedPostIDs)
		require.Len(t, out.Posts, 2)
	})
}
