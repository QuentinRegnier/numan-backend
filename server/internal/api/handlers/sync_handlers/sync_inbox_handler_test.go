package sync_handlers_test

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/sync_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSyncInboxHandler(t *testing.T) {
	t.Run("200_up_to_date_inbox_short_circuits_in_O1", func(t *testing.T) {
		_ = test.SetupTestRedis(t)
		require.NoError(t, redis.InboxActivity.SetPrimitive(context.Background(), int64(42), int64(1000)))

		r := setupSyncRouter(int64(42))
		w := performSyncRequest(r, "/sync/inbox", map[string]any{
			"client_updated_at": 2000,
		})
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

		var out sync_models.SyncInboxOutput
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		assert.False(t, out.NeedUpdate)
		assert.Equal(t, int64(1000), out.ServerUpdated)
	})

	t.Run("401_missing_userID", func(t *testing.T) {
		_ = test.SetupTestRedis(t)
		r := setupSyncRouter(nil)
		w := performSyncRequest(r, "/sync/inbox", map[string]any{"client_updated_at": 0})
		require.Equal(t, http.StatusUnauthorized, w.Code)
	})

	t.Run("400_negative_timestamp", func(t *testing.T) {
		_ = test.SetupTestRedis(t)
		r := setupSyncRouter(int64(42))
		w := performSyncRequest(r, "/sync/inbox", map[string]any{"client_updated_at": -10})
		require.Equal(t, http.StatusBadRequest, w.Code)
	})
}
