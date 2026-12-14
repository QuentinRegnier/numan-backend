package sync_handlers_test

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/sync_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGetDeltasHandler(t *testing.T) {
	t.Run("200_returns_modified_conversation_ids", func(t *testing.T) {
		_ = test.SetupTestRedis(t)
		r := setupSyncRouter(int64(42))

		w := performSyncRequest(r, "/sync/deltas", map[string]any{"since_ms": 0})
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

		var out sync_models.GetDeltasOutput
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		assert.NotNil(t, out.ModifiedConversationIDs)
	})

	t.Run("401_missing_userID", func(t *testing.T) {
		_ = test.SetupTestRedis(t)
		r := setupSyncRouter(nil)
		w := performSyncRequest(r, "/sync/deltas", map[string]any{"since_ms": 0})
		require.Equal(t, http.StatusUnauthorized, w.Code)
	})

	t.Run("400_negative_since_ms", func(t *testing.T) {
		_ = test.SetupTestRedis(t)
		r := setupSyncRouter(int64(42))
		w := performSyncRequest(r, "/sync/deltas", map[string]any{"since_ms": -1})
		require.Equal(t, http.StatusBadRequest, w.Code)
		var resp numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal(t, numan_error.CodeInvalidPayload, resp.Code)
	})
}
