package auth_handlers_test

import (
	"bytes"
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

func TestLoginHandler(t *testing.T) {
	_ = test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(1))
	t.Setenv("JWT_SECRET", "test-jwt-secret-key-for-login-handler")
	t.Setenv("NUMAN_IDENTITY_HMAC_SECRET", "test-hmac-secret-key-for-login")

	t.Run("200 OK authenticates valid credentials", func(t *testing.T) {
		setupAuthMockDBForLogin(t, 1001, "alice@numan.app", "SecretPass123", false, false)

		r := setupAuthTestRouter(nil, "")
		body, _ := json.Marshal(auth_models.LoginInput{
			Email:                  "alice@numan.app",
			PasswordHash:           "SecretPass123",
			FirebaseInstallationID: "fb-login-1",
		})
		req := httptest.NewRequest(http.MethodPost, "/login", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
		var out auth_models.LoginResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		assert.Equal(t, int64(1001), out.UserID)
		assert.NotEmpty(t, out.JWT)
		assert.NotEmpty(t, out.MasterToken)
	})

	t.Run("401 Unauthorized on wrong password", func(t *testing.T) {
		setupAuthMockDBForLogin(t, 1001, "alice@numan.app", "SecretPass123", false, false)

		r := setupAuthTestRouter(nil, "")
		body, _ := json.Marshal(auth_models.LoginInput{
			Email:                  "alice@numan.app",
			PasswordHash:           "WrongPass999",
			FirebaseInstallationID: "fb-login-1",
		})
		req := httptest.NewRequest(http.MethodPost, "/login", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		assert.Equal(t, http.StatusUnauthorized, w.Code)
		var errResp numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &errResp))
		assert.Equal(t, numan_error.CodeUnauthorized, errResp.Code)
	})

	t.Run("403 Forbidden on banned account", func(t *testing.T) {
		setupAuthMockDBForLogin(t, 1002, "banned@numan.app", "SecretPass123", true, false)

		r := setupAuthTestRouter(nil, "")
		body, _ := json.Marshal(auth_models.LoginInput{
			Email:                  "banned@numan.app",
			PasswordHash:           "SecretPass123",
			FirebaseInstallationID: "fb-login-2",
		})
		req := httptest.NewRequest(http.MethodPost, "/login", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		assert.Equal(t, http.StatusForbidden, w.Code)
	})

	t.Run("403 Forbidden on deactivated account", func(t *testing.T) {
		setupAuthMockDBForLogin(t, 1003, "deactivated@numan.app", "SecretPass123", false, true)

		r := setupAuthTestRouter(nil, "")
		body, _ := json.Marshal(auth_models.LoginInput{
			Email:                  "deactivated@numan.app",
			PasswordHash:           "SecretPass123",
			FirebaseInstallationID: "fb-login-3",
		})
		req := httptest.NewRequest(http.MethodPost, "/login", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		assert.Equal(t, http.StatusForbidden, w.Code)
		var errResp numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &errResp))
		assert.Equal(t, numan_error.CodeForbidden, errResp.Code)
	})

	t.Run("400 Bad Request on invalid JSON", func(t *testing.T) {
		r := setupAuthTestRouter(nil, "")
		req := httptest.NewRequest(http.MethodPost, "/login", bytes.NewBufferString(`{"email":"bad"}`))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		assert.Equal(t, http.StatusBadRequest, w.Code)
	})
}
