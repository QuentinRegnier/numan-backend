package gdpr_handlers

import (
	"database/sql/driver"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/gdpr_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGetDeletionStatusHandler(t *testing.T) {
	test.SetupTestRedis(t)

	t.Run("401 unauthorized when userID missing on GET /users/me/deletion-status", func(t *testing.T) {
		w := httptest.NewRecorder()
		setupGDPRTestRouter(0).ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/users/me/deletion-status", nil))
		assert.Equal(t, http.StatusUnauthorized, w.Code)
	})

	t.Run("200 OK on GET /users/me/deletion-status with no request", func(t *testing.T) {
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return test.NewMockRows([]string{"id"}, nil), nil
		}, nil)

		w := httptest.NewRecorder()
		setupGDPRTestRouter(42).ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/users/me/deletion-status", nil))
		require.Equal(t, http.StatusOK, w.Code)

		var out gdpr_models.DeletionStatusOutput
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		assert.False(t, out.HasRequest)
	})
}
