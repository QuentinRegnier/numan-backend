package auth_handlers_test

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
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/auth_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDeleteSessionHandler(t *testing.T) {
	_ = test.SetupTestRedis(t)
	ctx := context.Background()
	now := domain.NowMillis()

	require.NoError(t, cache_service.SetSessionInCache(ctx, auth_models.SessionsPayload{
		ID:                     7001,
		UserID:                 1001,
		FirebaseInstallationID: "fb-device-1",
		CreatedAt:              now,
		ExpiresAt:              now + int64(time.Hour/time.Millisecond),
	}))
	require.NoError(t, cache_service.SetSessionInCache(ctx, auth_models.SessionsPayload{
		ID:                     7002,
		UserID:                 2002,
		FirebaseInstallationID: "fb-device-2",
		CreatedAt:              now,
		ExpiresAt:              now + int64(time.Hour/time.Millisecond),
	}))

	t.Run("200 OK revokes owned session", func(t *testing.T) {
		r := setupAuthTestRouter(int64(1001), "fb-device-1")
		body, _ := json.Marshal(auth_models.DeleteSessionInput{SessionID: 7001})
		req := httptest.NewRequest(http.MethodDelete, "/session/delete", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
		assert.Contains(t, w.Body.String(), "Session révoquée")
	})

	t.Run("403 Forbidden when revoking another user's session", func(t *testing.T) {
		r := setupAuthTestRouter(int64(1001), "fb-device-1")
		body, _ := json.Marshal(auth_models.DeleteSessionInput{SessionID: 7002})
		req := httptest.NewRequest(http.MethodDelete, "/session/delete", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		assert.Equal(t, http.StatusForbidden, w.Code)
		var errResp numan_error.PublicErrorResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &errResp))
		assert.Equal(t, numan_error.CodeForbidden, errResp.Code)
	})

	t.Run("404 Not Found when session does not exist", func(t *testing.T) {
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return test.NewMockRows([]string{"id"}, nil), nil
		}, nil)
		r := setupAuthTestRouter(int64(1001), "fb-device-1")
		body, _ := json.Marshal(auth_models.DeleteSessionInput{SessionID: 999999})
		req := httptest.NewRequest(http.MethodDelete, "/session/delete", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		assert.Equal(t, http.StatusNotFound, w.Code)
	})

	t.Run("400 Bad Request on invalid JSON and 401 on missing auth", func(t *testing.T) {
		r := setupAuthTestRouter(int64(1001), "fb-device-1")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodDelete, "/session/delete", bytes.NewBufferString(`{}`)))
		assert.Equal(t, http.StatusBadRequest, w.Code)

		rUnauth := setupAuthTestRouter(nil, "")
		w2 := httptest.NewRecorder()
		rUnauth.ServeHTTP(w2, httptest.NewRequest(http.MethodDelete, "/session/delete", bytes.NewBufferString(`{"session_id":7001}`)))
		assert.Equal(t, http.StatusUnauthorized, w2.Code)
	})
}
