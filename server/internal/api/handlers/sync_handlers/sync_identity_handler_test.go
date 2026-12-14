package sync_handlers_test

import (
	"context"
	"database/sql/driver"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/sync_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/user_settings_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSyncIdentityHandler(t *testing.T) {
	t.Run("200_returns_updated_profile_and_settings", func(t *testing.T) {
		_ = test.SetupTestRedis(t)
		_, dbCleanup := test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return mockSyncUserRows(42, "alice_sync"), nil
		}, nil)
		t.Cleanup(dbCleanup)

		nowMs := domain.TimeToMillis(domain.NowTime().UTC())
		require.NoError(t, object_cache_service.SetUserSettings(context.Background(), user_settings_models.UserSettingsPayload{
			ID:        1,
			UserID:    42,
			UpdatedAt: nowMs,
		}))

		r := setupSyncRouter(int64(42))
		w := performSyncRequest(r, "/sync/identity", map[string]any{
			"profile_updated_at":  0,
			"settings_updated_at": 0,
		})
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

		var out sync_models.SyncIdentityOutput
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		assert.True(t, out.ProfileUpdated)
		assert.Equal(t, "alice_sync", out.Profile.Username)
		assert.True(t, out.SettingsUpdated)
	})

	t.Run("401_missing_userID", func(t *testing.T) {
		_ = test.SetupTestRedis(t)
		r := setupSyncRouter(nil)
		w := performSyncRequest(r, "/sync/identity", map[string]any{"profile_updated_at": 0})
		require.Equal(t, http.StatusUnauthorized, w.Code)
	})

	t.Run("400_negative_timestamp", func(t *testing.T) {
		_ = test.SetupTestRedis(t)
		r := setupSyncRouter(int64(42))
		w := performSyncRequest(r, "/sync/identity", map[string]any{"profile_updated_at": -1})
		require.Equal(t, http.StatusBadRequest, w.Code)
	})
}
