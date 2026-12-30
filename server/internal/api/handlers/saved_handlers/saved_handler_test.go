package saved_handlers_test

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSavePostHandler(t *testing.T) {
	t.Run("200_saves_existing_post_and_updates_L1_ZSET", func(t *testing.T) {
		r, _ := setupSavedTestEnv(t)
		seedSavedPostAndUser(t, 1001, 2001, 3001)

		w := performSavedRequest(r, http.MethodPost, "/saved/set", "1001", map[string]any{
			"post_id": 3001,
		})

		require.Equal(t, http.StatusOK, w.Code)
		var resp map[string]any
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal(t, true, resp["success"])
		assert.Equal(t, "SAVE_ADD", resp["operation"])

		ids, err := object_cache_service.GetSavedPostIDs(context.Background(), 1001, 0, 10)
		require.NoError(t, err)
		assert.Contains(t, ids, int64(3001))
	})

	t.Run("404_post_not_found_in_object_cache", func(t *testing.T) {
		r, _ := setupSavedTestEnv(t)

		w := performSavedRequest(r, http.MethodPost, "/saved/set", "1001", map[string]any{
			"post_id": 999999,
		})

		require.Equal(t, http.StatusNotFound, w.Code)
		var resp numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal(t, numan_error.CodeNotFound, resp.Code)
	})

	t.Run("400_missing_post_id", func(t *testing.T) {
		r, _ := setupSavedTestEnv(t)

		w := performSavedRequest(r, http.MethodPost, "/saved/set", "1001", map[string]any{})

		require.Equal(t, http.StatusBadRequest, w.Code)
		var resp numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal(t, numan_error.CodeInvalidPayload, resp.Code)
	})

	t.Run("401_missing_userID", func(t *testing.T) {
		r, _ := setupSavedTestEnv(t)

		w := performSavedRequest(r, http.MethodPost, "/saved/set", "", map[string]any{"post_id": 3001})

		require.Equal(t, http.StatusUnauthorized, w.Code)
	})
}

func TestUnsavePostHandler(t *testing.T) {
	t.Run("200_unsaves_existing_post_and_removes_from_L1_ZSET", func(t *testing.T) {
		r, _ := setupSavedTestEnv(t)
		seedSavedPostAndUser(t, 1001, 2001, 3001)
		require.NoError(t, object_cache_service.AddSavedToZSET(context.Background(), 1001, 3001, 1000))

		w := performSavedRequest(r, http.MethodDelete, "/saved/delete", "1001", map[string]any{
			"post_id": 3001,
		})

		require.Equal(t, http.StatusOK, w.Code)
		var resp map[string]any
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal(t, true, resp["success"])
		assert.Equal(t, "SAVE_REMOVE", resp["operation"])

		ids, err := object_cache_service.GetSavedPostIDs(context.Background(), 1001, 0, 10)
		require.NoError(t, err)
		assert.NotContains(t, ids, int64(3001))
	})

	t.Run("404_post_not_found_in_object_cache", func(t *testing.T) {
		r, _ := setupSavedTestEnv(t)

		w := performSavedRequest(r, http.MethodDelete, "/saved/delete", "1001", map[string]any{
			"post_id": 888888,
		})

		require.Equal(t, http.StatusNotFound, w.Code)
	})

	t.Run("400_invalid_post_id", func(t *testing.T) {
		r, _ := setupSavedTestEnv(t)

		w := performSavedRequest(r, http.MethodDelete, "/saved/delete", "1001", map[string]any{
			"post_id": -5,
		})

		require.Equal(t, http.StatusBadRequest, w.Code)
	})
}
