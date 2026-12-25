package auth_handlers_test

import (
	"bytes"
	"database/sql/driver"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/auth_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAddCertificationHandler(t *testing.T) {
	_ = test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(1))

	t.Run("200 OK adds valid federation certification", func(t *testing.T) {
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return mockUserRows(456789, "alice", "alice@example.com", "hash", false, false), nil
		}, nil)

		r := setupAuthTestRouter(int64(456789), "fb-1")
		body, _ := json.Marshal(auth_models.AddCertificationInput{
			Prestataire:     "federation_francaise",
			CertificationID: "LIC-98765",
		})
		req := httptest.NewRequest(http.MethodPost, "/certification", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
		var out auth_models.AddCertificationOutput
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		assert.Contains(t, out.Badges, "certification_federation_francaise")
	})

	t.Run("401 Unauthorized when caller missing", func(t *testing.T) {
		r := setupAuthTestRouter(nil, "")
		req := httptest.NewRequest(http.MethodPost, "/certification", bytes.NewBufferString(`{"prestataire":"federation_francaise","certification_id":"LIC-1"}`))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		assert.Equal(t, http.StatusUnauthorized, w.Code)
	})

	t.Run("400 Bad Request on invalid JSON payload", func(t *testing.T) {
		r := setupAuthTestRouter(int64(456789), "fb-1")
		req := httptest.NewRequest(http.MethodPost, "/certification", bytes.NewBufferString(`{invalid`))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		assert.Equal(t, http.StatusBadRequest, w.Code)
		var errResp numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &errResp))
		assert.Equal(t, numan_error.CodeInvalidPayload, errResp.Code)
	})

	t.Run("404 Not Found when user profile does not exist", func(t *testing.T) {
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return mockEmptyUserRows(), nil
		}, nil)

		r := setupAuthTestRouter(int64(999999), "fb-1")
		body, _ := json.Marshal(auth_models.AddCertificationInput{
			Prestataire:     "federation_francaise",
			CertificationID: "LIC-98765",
		})
		req := httptest.NewRequest(http.MethodPost, "/certification", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		assert.Equal(t, http.StatusNotFound, w.Code)
		var errResp numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &errResp))
		assert.Equal(t, numan_error.CodeNotFound, errResp.Code)
	})

	t.Run("403 Forbidden on unknown federation", func(t *testing.T) {
		r := setupAuthTestRouter(int64(456789), "fb-1")
		body, _ := json.Marshal(auth_models.AddCertificationInput{
			Prestataire:     "federation_inconnue",
			CertificationID: "LIC-1",
		})
		req := httptest.NewRequest(http.MethodPost, "/certification", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		assert.Equal(t, http.StatusForbidden, w.Code)
	})
}
