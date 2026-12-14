package search_handlers_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/search_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAutocompleteTextHandler(t *testing.T) {
	t.Run("200_returns_matching_users_and_communities", func(t *testing.T) {
		_ = test.SetupTestRedis(t)
		ctx := context.Background()
		require.NoError(t, cache_service.UpdateUserLiteInSpeedCache(ctx, lite_models.UserLiteRequest{
			ID: 501, Username: "alice_dev", Grade: variables.UserGradeUser, TrustScore: 0.90,
		}))

		r := setupSearchRouter(42)
		req := httptest.NewRequest(http.MethodPost, "/search/autocomplete/text", bytes.NewBufferString(`{"query":"alice","offset":0,"limit":10}`))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		require.Equal(t, http.StatusOK, w.Code)
		var out search_models.AutocompleteTextOutput
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		assert.NotNil(t, out.Users)
		assert.NotNil(t, out.Communities)
	})

	t.Run("401_missing_userID", func(t *testing.T) {
		_ = test.SetupTestRedis(t)
		r := setupSearchRouter(0)
		req := httptest.NewRequest(http.MethodPost, "/search/autocomplete/text", bytes.NewBufferString(`{"query":"alice","limit":10}`))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		require.Equal(t, http.StatusUnauthorized, w.Code)
		var resp numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal(t, numan_error.CodeUserIsNotIdentified, resp.Code)
	})

	t.Run("400_invalid_json", func(t *testing.T) {
		_ = test.SetupTestRedis(t)
		r := setupSearchRouter(42)
		req := httptest.NewRequest(http.MethodPost, "/search/autocomplete/text", bytes.NewBufferString(`{bad`))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		require.Equal(t, http.StatusBadRequest, w.Code)
	})
}
