package user_settings_handlers_test

import (
	"context"
	"net/http"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/user_settings_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/stretchr/testify/require"
)

func TestUpdateNotificationsHandler(t *testing.T) {
	t.Run("200_updates_notification_settings", func(t *testing.T) {
		_ = test.SetupTestRedis(t)
		require.NoError(t, object_cache_service.SetUserSettings(context.Background(), user_settings_models.UserSettingsPayload{
			ID: 501, UserID: 42,
		}))

		r := setupUserSettingsRouter(int64(42))
		w := performSettingsRequest(r, http.MethodPut, "/settings/notifications/update", map[string]any{
			"push_enabled":  true,
			"email_enabled": false,
		})
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	})

	t.Run("401_missing_userID", func(t *testing.T) {
		_ = test.SetupTestRedis(t)
		r := setupUserSettingsRouter(nil)
		w := performSettingsRequest(r, http.MethodPut, "/settings/notifications/update", map[string]any{"push_enabled": true})
		require.Equal(t, http.StatusUnauthorized, w.Code)
	})

	t.Run("400_malformed_json", func(t *testing.T) {
		_ = test.SetupTestRedis(t)
		r := setupUserSettingsRouter(int64(42))
		w := performSettingsRequest(r, http.MethodPut, "/settings/notifications/update", `{bad`)
		require.Equal(t, http.StatusBadRequest, w.Code)
	})
}
