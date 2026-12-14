package search_handlers_test

import (
	"bytes"
	"database/sql/driver"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/search_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSearchPostHandler(t *testing.T) {
	t.Run("200_filter_only_global_ranking_from_L1", func(t *testing.T) {
		_ = test.SetupTestRedis(t)
		_, dbCleanup := test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return test.NewMockRows([]string{"id"}, nil), nil
		}, nil)
		t.Cleanup(dbCleanup)

		r := setupSearchRouter(42)
		req := httptest.NewRequest(http.MethodPost, "/search/post", bytes.NewBufferString(`{"query":"","filter":"likes","offset":0,"limit":10}`))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		require.Equal(t, http.StatusOK, w.Code)
		var out search_models.SearchPostOutput
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		assert.NotNil(t, out.Posts)
	})

	t.Run("200_hashtag_search_from_L1", func(t *testing.T) {
		_ = test.SetupTestRedis(t)
		_, dbCleanup := test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return test.NewMockRows([]string{"id"}, nil), nil
		}, nil)
		t.Cleanup(dbCleanup)

		r := setupSearchRouter(42)
		req := httptest.NewRequest(http.MethodPost, "/search/post", bytes.NewBufferString(`{"query":"#golang","filter":"recent","offset":0,"limit":10}`))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		require.Equal(t, http.StatusOK, w.Code)
	})

	t.Run("401_missing_userID", func(t *testing.T) {
		_ = test.SetupTestRedis(t)
		r := setupSearchRouter(0)
		req := httptest.NewRequest(http.MethodPost, "/search/post", bytes.NewBufferString(`{"query":"","filter":"likes","offset":0,"limit":10}`))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		require.Equal(t, http.StatusUnauthorized, w.Code)
		var resp numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal(t, numan_error.CodeUserIsNotIdentified, resp.Code)
	})

	t.Run("400_empty_query_without_filter", func(t *testing.T) {
		_ = test.SetupTestRedis(t)
		r := setupSearchRouter(42)
		req := httptest.NewRequest(http.MethodPost, "/search/post", bytes.NewBufferString(`{"query":"","offset":0,"limit":10}`))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		require.Equal(t, http.StatusBadRequest, w.Code)
		var resp numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal(t, numan_error.CodeInvalidPayload, resp.Code)
	})
}
