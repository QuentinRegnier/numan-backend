package user_settings_handlers_test

import (
	"net/http"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/stretchr/testify/require"
)

func TestCheckUsernameHandler(t *testing.T) {
	t.Run("200_available_username", func(t *testing.T) {
		_ = test.SetupTestRedis(t)
		_, dbCleanup := test.SetupMockDB(t, mockSettingsDBQuery(42, "alice", false), nil)
		t.Cleanup(dbCleanup)

		r := setupUserSettingsRouter(nil)
		w := performSettingsRequest(r, http.MethodPost, "/check-username", map[string]any{
			"username": "newuniqueuser1",
		})
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	})

	t.Run("409_taken_username", func(t *testing.T) {
		_ = test.SetupTestRedis(t)
		_, dbCleanup := test.SetupMockDB(t, mockSettingsDBQuery(42, "alice", true), nil)
		t.Cleanup(dbCleanup)

		r := setupUserSettingsRouter(nil)
		w := performSettingsRequest(r, http.MethodPost, "/check-username", map[string]any{
			"username": "takenuser1",
		})
		require.Equal(t, http.StatusConflict, w.Code)
	})

	t.Run("400_missing_username", func(t *testing.T) {
		_ = test.SetupTestRedis(t)
		r := setupUserSettingsRouter(nil)
		w := performSettingsRequest(r, http.MethodPost, "/check-username", `{}`)
		require.Equal(t, http.StatusBadRequest, w.Code)
	})
}
