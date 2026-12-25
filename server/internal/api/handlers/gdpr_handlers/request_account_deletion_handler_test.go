package gdpr_handlers

import (
	"bytes"
	"database/sql/driver"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/gdpr_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRequestAccountDeletionHandler(t *testing.T) {
	test.SetupTestRedis(t)

	t.Run("DELETE /users/me returns 401 when unauthenticated", func(t *testing.T) {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodDelete, "/users/me", bytes.NewBufferString(`{"password_hash":"pw-hash-ok","acknowledge_dm_retention":true}`))
		req.Header.Set("Content-Type", "application/json")
		setupGDPRTestRouter(0).ServeHTTP(w, req)
		assert.Equal(t, http.StatusUnauthorized, w.Code)
	})

	t.Run("DELETE /users/me returns 400 when acknowledge_dm_retention is false", func(t *testing.T) {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodDelete, "/users/me", bytes.NewBufferString(`{"password_hash":"pw-hash-ok","acknowledge_dm_retention":false}`))
		req.Header.Set("Content-Type", "application/json")
		setupGDPRTestRouter(42).ServeHTTP(w, req)
		assert.Equal(t, http.StatusBadRequest, w.Code)
	})

	t.Run("DELETE /users/me returns 200 OK when authenticated and valid", func(t *testing.T) {
		test.SetupMockDB(t,
			func(query string, args []driver.NamedValue) (driver.Rows, error) {
				if strings.Contains(query, "auth.func_load_user") {
					return mockHandlerUserRows(42), nil
				}
				return test.NewMockRows(nil, nil), nil
			},
			func(query string, args []driver.NamedValue) (driver.Result, error) {
				return driver.RowsAffected(1), nil
			},
		)

		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodDelete, "/users/me", bytes.NewBufferString(`{"password_hash":"pw-hash-ok","acknowledge_dm_retention":true}`))
		req.Header.Set("Content-Type", "application/json")
		setupGDPRTestRouter(42).ServeHTTP(w, req)
		require.Equal(t, http.StatusOK, w.Code)

		var out gdpr_models.DeleteAccountRequestOutput
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		assert.Greater(t, out.RequestID, int64(0))
	})

	t.Run("400 bad request on POST /users/me/delete-request without acknowledge_dm_retention", func(t *testing.T) {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/users/me/delete-request", bytes.NewBufferString(`{"password_hash":"pw-hash-ok","acknowledge_dm_retention":false}`))
		req.Header.Set("Content-Type", "application/json")
		setupGDPRTestRouter(42).ServeHTTP(w, req)
		assert.Equal(t, http.StatusBadRequest, w.Code)
	})

	t.Run("200 OK on POST /users/me/delete-request", func(t *testing.T) {
		test.SetupMockDB(t,
			func(query string, args []driver.NamedValue) (driver.Rows, error) {
				if strings.Contains(query, "auth.func_load_user") {
					return mockHandlerUserRows(42), nil
				}
				return test.NewMockRows(nil, nil), nil
			},
			func(query string, args []driver.NamedValue) (driver.Result, error) {
				return driver.RowsAffected(1), nil
			},
		)

		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/users/me/delete-request", bytes.NewBufferString(`{"password_hash":"pw-hash-ok","acknowledge_dm_retention":true}`))
		req.Header.Set("Content-Type", "application/json")
		setupGDPRTestRouter(42).ServeHTTP(w, req)
		require.Equal(t, http.StatusOK, w.Code)

		var out gdpr_models.DeleteAccountRequestOutput
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		assert.Greater(t, out.RequestID, int64(0))
	})
}
