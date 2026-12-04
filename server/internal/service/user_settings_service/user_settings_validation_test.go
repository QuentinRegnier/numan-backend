package user_settings_service_test

import (
	"context"
	"database/sql/driver"
	"net/http"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/user_settings_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	repoRedis "github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/user_settings_service"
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

func assertSettingsAppErrorNotDoubleWrapped(t *testing.T, err error, expectedStatus int, expectedCode string) {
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

func TestUserSettingsServices_InvalidPayloads_NoRedisSideEffects(t *testing.T) {
	_ = test.SetupTestRedis(t)
	ctx := context.Background()

	initialKeys, err := repoRedis.ScanKeys(ctx, "*", 200)
	require.NoError(t, err)

	// 1. CheckUsernameAvailability rejects malformed usernames immediately
	assert.False(t, user_settings_service.CheckUsernameAvailability(ctx, ""))
	assert.False(t, user_settings_service.CheckUsernameAvailability(ctx, "ab"))
	assert.False(t, user_settings_service.CheckUsernameAvailability(ctx, "alice_99"))

	// 2. UpdateProfile validation
	_, err = user_settings_service.UpdateProfile(ctx, 0, user_settings_models.UpdateProfileInput{
		Username:  "Alice123",
		Email:     "alice@numan.app",
		FirstName: "Alice",
		LastName:  "Dupont",
	})
	assertBadRequest(t, err)

	_, err = user_settings_service.UpdateProfile(ctx, 10, user_settings_models.UpdateProfileInput{
		Username:  "bad_user",
		Email:     "alice@numan.app",
		FirstName: "Alice",
		LastName:  "Dupont",
	})
	assertBadRequest(t, err)

	// 3. UpdatePrivacy validation
	_, err = user_settings_service.UpdatePrivacy(ctx, 0, user_settings_models.UpdatePrivacyInput{})
	assertBadRequest(t, err)

	_, err = user_settings_service.UpdatePrivacy(ctx, 10, user_settings_models.UpdatePrivacyInput{
		PostVisibilityDefault: 3,
	})
	assertBadRequest(t, err)

	_, err = user_settings_service.UpdatePrivacy(ctx, 10, user_settings_models.UpdatePrivacyInput{
		ProfileVisibility: 9,
	})
	assertBadRequest(t, err)

	// 4. UpdateNotifications validation
	_, err = user_settings_service.UpdateNotifications(ctx, 0, user_settings_models.UpdateNotificationsInput{})
	assertBadRequest(t, err)

	// 5. UpdateDisplay validation
	_, err = user_settings_service.UpdateDisplay(ctx, 0, user_settings_models.UpdateDisplayInput{})
	assertBadRequest(t, err)

	_, err = user_settings_service.UpdateDisplay(ctx, 10, user_settings_models.UpdateDisplayInput{Theme: 3})
	assertBadRequest(t, err)

	_, err = user_settings_service.UpdateDisplay(ctx, 10, user_settings_models.UpdateDisplayInput{Language: -1})
	assertBadRequest(t, err)

	// Assert zero Redis or queue mutations occurred
	finalKeys, err := repoRedis.ScanKeys(ctx, "*", 200)
	require.NoError(t, err)
	assert.ElementsMatch(t, initialKeys, finalKeys)

	queueKeys, err := repoRedis.ScanKeys(ctx, "request_cache:q:*", 200)
	require.NoError(t, err)
	assert.Empty(t, queueKeys)
}

func TestUserSettingsServices_ErrorPropagationAndCachedUpdates(t *testing.T) {
	ctx := context.Background()

	t.Run("L3 database error propagates without double-wrapping", func(t *testing.T) {
		test.SetupTestRedis(t)
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return nil, numan_error.New("simulated pg failure")
		}, nil)

		_, errDisp := user_settings_service.UpdateDisplay(ctx, 50, user_settings_models.UpdateDisplayInput{Language: 1, Theme: 1})
		assertSettingsAppErrorNotDoubleWrapped(t, errDisp, http.StatusInternalServerError, numan_error.CodeDatabaseError)

		_, errNotif := user_settings_service.UpdateNotifications(ctx, 50, user_settings_models.UpdateNotificationsInput{MasterPushEnabled: true})
		assertSettingsAppErrorNotDoubleWrapped(t, errNotif, http.StatusInternalServerError, numan_error.CodeDatabaseError)

		_, errPriv := user_settings_service.UpdatePrivacy(ctx, 50, user_settings_models.UpdatePrivacyInput{ProfileVisibility: 0})
		assertSettingsAppErrorNotDoubleWrapped(t, errPriv, http.StatusInternalServerError, numan_error.CodeDatabaseError)
	})

	t.Run("L1 cached settings updates persist to L1 and enqueue Write-Behind", func(t *testing.T) {
		test.SetupTestRedis(t)
		now := domain.NowMillis()
		seed := user_settings_models.UserSettingsPayload{
			ID:        600,
			UserID:    60,
			CreatedAt: now,
			UpdatedAt: now,
		}
		require.NoError(t, object_cache_service.SetUserSettings(ctx, seed))

		dispOut, errDisp := user_settings_service.UpdateDisplay(ctx, 60, user_settings_models.UpdateDisplayInput{
			Language:       2,
			Theme:          1,
			SafeForCommute: true,
		})
		require.NoError(t, errDisp)
		assert.Greater(t, dispOut.UserSettingsUpdateAt, int64(0))

		notifOut, errNotif := user_settings_service.UpdateNotifications(ctx, 60, user_settings_models.UpdateNotificationsInput{
			MasterPushEnabled:  true,
			MasterEmailEnabled: true,
		})
		require.NoError(t, errNotif)
		assert.Greater(t, notifOut.UserSettingsUpdateAt, int64(0))

		privOut, errPriv := user_settings_service.UpdatePrivacy(ctx, 60, user_settings_models.UpdatePrivacyInput{
			ProfileVisibility:     1,
			PostVisibilityDefault: 1,
		})
		require.NoError(t, errPriv)
		assert.Greater(t, privOut.UserSettingsUpdateAt, int64(0))

		updated, errGet := object_cache_service.GetUserSettingsCascade(ctx, 60)
		require.NoError(t, errGet)
		assert.Equal(t, 2, updated.DisplayAndContent.Language)
		assert.True(t, updated.Notifications.MasterPushEnabled)
		assert.Equal(t, 1, updated.Privacy.ProfileVisibility)
	})
}
