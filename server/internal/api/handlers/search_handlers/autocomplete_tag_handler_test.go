package search_handlers_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/search_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAutocompleteTagHandler(t *testing.T) {
	t.Run("200_returns_matching_tags_from_L1", func(t *testing.T) {
		_ = test.SetupTestRedis(t)
		ctx := context.Background()
		require.NoError(t, cache_service.StoreTagInSpeedCache(ctx, "golang"))
		require.NoError(t, cache_service.StoreTagInSpeedCache(ctx, "gopher"))
		require.NoError(t, cache_service.StoreTagInSpeedCache(ctx, "rust"))

		r := setupSearchRouter(42)
		req := httptest.NewRequest(http.MethodPost, "/search/autocomplete/tags", bytes.NewBufferString(`{"query":"go","offset":0,"limit":10}`))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		require.Equal(t, http.StatusOK, w.Code)
		var out search_models.AutocompleteTagOutput
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		assert.Contains(t, out.Tags, "golang")
		assert.Contains(t, out.Tags, "gopher")
		assert.NotContains(t, out.Tags, "rust")
	})

	t.Run("401_missing_userID", func(t *testing.T) {
		_ = test.SetupTestRedis(t)
		r := setupSearchRouter(0)
		req := httptest.NewRequest(http.MethodPost, "/search/autocomplete/tags", bytes.NewBufferString(`{"query":"go","limit":10}`))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		require.Equal(t, http.StatusUnauthorized, w.Code)
		var resp numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal(t, numan_error.CodeUserIsNotIdentified, resp.Code)
	})

	t.Run("400_empty_query", func(t *testing.T) {
		_ = test.SetupTestRedis(t)
		r := setupSearchRouter(42)
		req := httptest.NewRequest(http.MethodPost, "/search/autocomplete/tags", bytes.NewBufferString(`{"query":"   ","limit":10}`))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		require.Equal(t, http.StatusBadRequest, w.Code)
		var resp numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal(t, numan_error.CodeInvalidPayload, resp.Code)
	})
}
