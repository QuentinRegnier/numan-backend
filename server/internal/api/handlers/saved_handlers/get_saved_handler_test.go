package saved_handlers_test

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/post_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGetSavedPostsHandler(t *testing.T) {
	t.Run("200_returns_hydrated_saved_posts_from_L1", func(t *testing.T) {
		r, _ := setupSavedTestEnv(t)
		seedSavedPostAndUser(t, 1001, 2001, 3001)
		require.NoError(t, object_cache_service.AddSavedToZSET(context.Background(), 1001, 3001, float64(domain.TimeToMillis(time.Now().UTC()))))

		w := performSavedRequest(r, http.MethodPost, "/saved/get", "1001", map[string]any{
			"limit":  20,
			"offset": 0,
		})

		require.Equal(t, http.StatusOK, w.Code)
		var out []post_models.GetPostOutput
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		require.Len(t, out, 1)
		assert.Contains(t, w.Body.String(), "3001")
	})

	t.Run("200_returns_empty_list_when_no_saved_posts", func(t *testing.T) {
		r, _ := setupSavedTestEnv(t)

		w := performSavedRequest(r, http.MethodPost, "/saved/get", "1002", map[string]any{
			"limit":  10,
			"offset": 0,
		})

		require.Equal(t, http.StatusOK, w.Code)
		var out []post_models.GetPostOutput
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		assert.Empty(t, out)
	})

	t.Run("401_missing_userID", func(t *testing.T) {
		r, _ := setupSavedTestEnv(t)
		w := performSavedRequest(r, http.MethodPost, "/saved/get", "", map[string]any{"limit": 10})
		require.Equal(t, http.StatusUnauthorized, w.Code)
		var resp numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal(t, numan_error.CodeUserIsNotIdentified, resp.Code)
	})

	t.Run("400_invalid_limit_or_json", func(t *testing.T) {
		r, _ := setupSavedTestEnv(t)
		w := performSavedRequest(r, http.MethodPost, "/saved/get", "1001", map[string]any{"limit": 500})
		require.Equal(t, http.StatusBadRequest, w.Code)
		var resp numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal(t, numan_error.CodeInvalidPayload, resp.Code)
	})
}
