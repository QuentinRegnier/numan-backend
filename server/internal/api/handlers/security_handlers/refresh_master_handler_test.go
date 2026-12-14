package security_handlers_test

import (
	"bytes"
	"context"
	"database/sql/driver"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/security_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRefreshMasterHandler(t *testing.T) {
	t.Run("200_resets_master_token_and_ratchet", func(t *testing.T) {
		t.Setenv("JWT_SECRET", "test-jwt-secret-security-handlers")
		_ = test.SetupTestRedis(t)
		require.NoError(t, pkg.InitSnowflake(1))

		const (
			userID        = int64(7002)
			deviceID      = "fid-refresh-master-1"
			masterToken   = "old-master-token-123"
			currentSecret = "secret-before-reset"
		)
		now := domain.NowTime().UTC()
		_, dbCleanup := test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return test.NewMockRows(
				[]string{"id", "user_id", "master_token", "firebase_installation_id", "device_info", "ip_history", "created_at", "expires_at"},
				[][]driver.Value{{
					int64(9002), userID, masterToken, deviceID, []byte(`{}`), `{}`,
					domain.TimeToMillis(now), domain.TimeToMillis(now.Add(24 * time.Hour)),
				}},
			), nil
		}, nil)
		t.Cleanup(dbCleanup)

		sess := makeTestSession(9002, userID, deviceID, masterToken, currentSecret)
		require.NoError(t, cache_service.SetSessionInCache(context.Background(), sess))

		r := setupSecurityRouter()
		body := []byte(`{"id_user":7002,"master_token":"old-master-token-123","username":"alice"}`)
		ts := nowTimestampStr(t)
		req := httptest.NewRequest(http.MethodPost, "/refresh/master", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Timestamp", ts)
		req.Header.Set("X-Signature", signSecurityRequest(req, body, ts, masterToken))

		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
		assert.NotEmpty(t, w.Header().Get("X-Signature"))
		assert.NotEmpty(t, w.Header().Get("X-Timestamp"))

		var resp security_models.RefreshMasterResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.NotEmpty(t, resp.MasterToken)
		assert.NotEmpty(t, resp.Token)
		assert.Equal(t, "Master Reset Successful", resp.Message)
	})

	t.Run("403_invalid_hmac_signature", func(t *testing.T) {
		_ = test.SetupTestRedis(t)
		sess := makeTestSession(9003, 7003, "fid-master-bad", "old-master-token-bad", "sec")
		require.NoError(t, cache_service.SetSessionInCache(context.Background(), sess))

		r := setupSecurityRouter()
		body := []byte(`{"id_user":7003,"master_token":"old-master-token-bad","username":"alice"}`)
		req := httptest.NewRequest(http.MethodPost, "/refresh/master", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Timestamp", nowTimestampStr(t))
		req.Header.Set("X-Signature", "invalid-hmac")

		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		require.Equal(t, http.StatusForbidden, w.Code)
		var resp numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal(t, numan_error.CodeForbidden, resp.Code)
	})

	t.Run("403_session_not_found", func(t *testing.T) {
		_ = test.SetupTestRedis(t)
		_, dbCleanup := test.SetupMockDB(t, nil, nil)
		t.Cleanup(dbCleanup)

		r := setupSecurityRouter()
		body := []byte(`{"id_user":7004,"master_token":"unknown-master","username":"alice"}`)
		ts := nowTimestampStr(t)
		req := httptest.NewRequest(http.MethodPost, "/refresh/master", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Timestamp", ts)
		req.Header.Set("X-Signature", signSecurityRequest(req, body, ts, "unknown-master"))

		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		require.Equal(t, http.StatusForbidden, w.Code)
		var resp numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal(t, numan_error.CodeForbidden, resp.Code)
	})
}
