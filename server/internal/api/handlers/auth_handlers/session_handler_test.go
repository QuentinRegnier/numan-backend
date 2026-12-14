package auth_handlers_test

import (
	"database/sql/driver"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/auth_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGetSessionsHandler(t *testing.T) {
	t.Run("200 OK returns sanitized active sessions", func(t *testing.T) {
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return mockSessionViewRows(5501), nil
		}, nil)

		r := setupAuthTestRouter(int64(1001), "fb-1")
		req := httptest.NewRequest(http.MethodGet, "/session/get", nil)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
		var sessions []auth_models.SessionView
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &sessions))
		require.Len(t, sessions, 1)
		assert.Equal(t, int64(5501), sessions[0].ID)
		assert.NotContains(t, w.Body.String(), "master_token")
	})

	t.Run("401 Unauthorized when caller missing", func(t *testing.T) {
		r := setupAuthTestRouter(nil, "")
		req := httptest.NewRequest(http.MethodGet, "/session/get", nil)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		assert.Equal(t, http.StatusUnauthorized, w.Code)
	})
}
