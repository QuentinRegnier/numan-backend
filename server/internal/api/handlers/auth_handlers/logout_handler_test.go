package auth_handlers_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/auth_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLogoutHandler(t *testing.T) {
	_ = test.SetupTestRedis(t)
	ctx := context.Background()
	now := domain.NowMillis()

	require.NoError(t, cache_service.SetSessionInCache(ctx, auth_models.SessionsPayload{
		ID:                     8001,
		UserID:                 1001,
		FirebaseInstallationID: "fb-logout-1",
		CreatedAt:              now,
		ExpiresAt:              now + int64(time.Hour/time.Millisecond),
	}))

	t.Run("200 OK logs out current device", func(t *testing.T) {
		r := setupAuthTestRouter(int64(1001), "fb-logout-1")
		req := httptest.NewRequest(http.MethodPost, "/logout", nil)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
		assert.Contains(t, w.Body.String(), "Déconnexion réussie")
	})

	t.Run("200 OK idempotent when firebase_installation_id is empty", func(t *testing.T) {
		r := setupAuthTestRouter(int64(1001), "")
		req := httptest.NewRequest(http.MethodPost, "/logout", nil)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		assert.Equal(t, http.StatusOK, w.Code)
	})

	t.Run("401 Unauthorized when caller missing", func(t *testing.T) {
		r := setupAuthTestRouter(nil, "")
		req := httptest.NewRequest(http.MethodPost, "/logout", nil)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		assert.Equal(t, http.StatusUnauthorized, w.Code)
	})
}
