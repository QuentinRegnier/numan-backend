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

func TestSignUpHandler(t *testing.T) {
	_ = test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(1))
	t.Setenv("JWT_SECRET", "test-jwt-secret-key-for-signup-handler")
	t.Setenv("NUMAN_IDENTITY_HMAC_SECRET", "test-hmac-secret-key-for-signup")

	t.Run("200 OK creates new user and session", func(t *testing.T) {
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return test.NewMockRows([]string{"exists"}, [][]driver.Value{{false}}), nil
		}, func(query string, args []driver.NamedValue) (driver.Result, error) {
			return driver.RowsAffected(1), nil
		})

		r := setupAuthTestRouter(nil, "")
		body, _ := json.Marshal(auth_models.SignUpInput{
			Username:               "FreshUser2026",
			Email:                  "fresh.user2026@numan.app",
			Phone:                  "+33611223344",
			PasswordHash:           "SuperSecretPass123",
			FirstName:              "Fresh",
			LastName:               "User",
			Birthdate:              "15051995",
			Gender:                 1,
			FirebaseInstallationID: "fb-signup-clean-1",
		})
		req := httptest.NewRequest(http.MethodPost, "/signup", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
		var out auth_models.SignUpResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		assert.Greater(t, out.UserID, int64(0))
		assert.NotEmpty(t, out.JWT)
		assert.NotEmpty(t, out.MasterToken)
	})

	t.Run("400 Bad Request on invalid JSON or underage", func(t *testing.T) {
		r := setupAuthTestRouter(nil, "")
		req := httptest.NewRequest(http.MethodPost, "/signup", bytes.NewBufferString(`{"username":"ab"}`))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		assert.Equal(t, http.StatusBadRequest, w.Code)
		var errResp numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &errResp))
		assert.Equal(t, numan_error.CodeInvalidPayload, errResp.Code)
	})
}
