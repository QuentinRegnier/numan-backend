package two_factor_handlers_test

import (
	"context"
	"database/sql/driver"
	"net/http"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/auth_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg/security"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/stretchr/testify/require"
)

func TestConfirmTwoFactorSetupHandler(t *testing.T) {
	t.Run("200_confirms_email_2fa_setup", func(t *testing.T) {
		_ = test.SetupTestRedis(t)
		_, dbCleanup := test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return mockTwoFactorUserRows(42, "alice", "alice@example.com", "$2a$10$hash", "", 0), nil
		}, nil)
		t.Cleanup(dbCleanup)

		require.NoError(t, cache_service.SavePreAuthSession(context.Background(), auth_models.PreAuthSession{
			Token:     "setup-tok-email-1",
			Flow:      "setup",
			UserID:    42,
			Method:    variables.TwoFactorMethodEmail,
			CodeHash:  security.HashEmailOTP("654321"),
			CreatedAt: domain.NowMillis(),
		}))

		r := setupTwoFactorRouter(int64(42))
		w := performTwoFactorRequest(r, http.MethodPost, "/auth/2fa/confirm", map[string]any{
			"setup_token": "setup-tok-email-1",
			"code":        "654321",
		})
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	})

	t.Run("401_missing_userID", func(t *testing.T) {
		_ = test.SetupTestRedis(t)
		r := setupTwoFactorRouter(nil)
		w := performTwoFactorRequest(r, http.MethodPost, "/auth/2fa/confirm", map[string]any{
			"setup_token": "setup-tok-email-1",
			"code":        "654321",
		})
		require.Equal(t, http.StatusUnauthorized, w.Code)
	})

	t.Run("400_malformed_json", func(t *testing.T) {
		_ = test.SetupTestRedis(t)
		r := setupTwoFactorRouter(int64(42))
		w := performTwoFactorRequest(r, http.MethodPost, "/auth/2fa/confirm", `{bad`)
		require.Equal(t, http.StatusBadRequest, w.Code)
	})
}
