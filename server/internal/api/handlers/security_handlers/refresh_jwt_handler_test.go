package security_handlers_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/security_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRefreshJWTHandler(t *testing.T) {
	t.Run("200_rotates_ratchet_and_returns_signed_new_jwt", func(t *testing.T) {
		t.Setenv("JWT_SECRET", "test-jwt-secret-security-handlers")
		_ = test.SetupTestRedis(t)
		require.NoError(t, pkg.InitSnowflake(1))

		const (
			userID        = int64(7001)
			deviceID      = "fid-refresh-jwt-1"
			masterToken   = "master-tok-jwt-1"
			currentSecret = "secret-current-1"
		)
		oldJWT, err := pkg.GenerateToken(userID, deviceID, 3600)
		require.NoError(t, err)

		sess := makeTestSession(9001, userID, deviceID, masterToken, currentSecret)
		require.NoError(t, cache_service.SetSessionInCache(context.Background(), sess))

		r := setupSecurityRouter()
		body := []byte(`{}`)
		ts := nowTimestampStr(t)
		req := httptest.NewRequest(http.MethodPost, "/refresh/jwt", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+oldJWT)
		req.Header.Set("X-Secret", currentSecret)
		req.Header.Set("X-Timestamp", ts)
		req.Header.Set("X-Signature", signSecurityRequest(req, body, ts, currentSecret))

		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
		assert.NotEmpty(t, w.Header().Get("X-Signature"))
		assert.NotEmpty(t, w.Header().Get("X-Timestamp"))

		var resp security_models.RefreshJWTResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.NotEmpty(t, resp.Token)
		assert.Equal(t, "Renouvellement OK", resp.Message)
	})

	t.Run("403_invalid_hmac_signature", func(t *testing.T) {
		t.Setenv("JWT_SECRET", "test-jwt-secret-security-handlers")
		_ = test.SetupTestRedis(t)
		oldJWT, err := pkg.GenerateToken(7001, "fid-refresh-jwt-2", 3600)
		require.NoError(t, err)

		r := setupSecurityRouter()
		req := httptest.NewRequest(http.MethodPost, "/refresh/jwt", bytes.NewBufferString(`{}`))
		req.Header.Set("Authorization", "Bearer "+oldJWT)
		req.Header.Set("X-Secret", "secret-current-2")
		req.Header.Set("X-Timestamp", nowTimestampStr(t))
		req.Header.Set("X-Signature", "deadbeef")

		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		require.Equal(t, http.StatusForbidden, w.Code)
		var resp numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal(t, numan_error.CodeForbidden, resp.Code)
	})

	t.Run("400_missing_security_headers", func(t *testing.T) {
		_ = test.SetupTestRedis(t)
		r := setupSecurityRouter()
		req := httptest.NewRequest(http.MethodPost, "/refresh/jwt", bytes.NewBufferString(`{}`))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		require.Equal(t, http.StatusBadRequest, w.Code)
		var resp numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal(t, numan_error.CodeInvalidPayload, resp.Code)
	})
}
