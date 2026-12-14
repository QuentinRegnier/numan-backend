package two_factor_handlers_test

import (
	"context"
	"database/sql/driver"
	"net/http"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/auth_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/stretchr/testify/require"
)

func TestSendTwoFactorEmailCodeHandler(t *testing.T) {
	t.Run("200_generates_and_sends_email_otp", func(t *testing.T) {
		_ = test.SetupTestRedis(t)
		_, dbCleanup := test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return mockTwoFactorUserRows(42, "alice", "alice@example.com", "$2a$10$hash", "", variables.TwoFactorBitEmail), nil
		}, nil)
		t.Cleanup(dbCleanup)

		require.NoError(t, cache_service.SavePreAuthSession(context.Background(), auth_models.PreAuthSession{
			Token:            "preauth-send-email-1",
			Flow:             "login",
			UserID:           42,
			Method:           variables.TwoFactorMethodEmail,
			AvailableMethods: []int{variables.TwoFactorMethodEmail},
			CreatedAt:        domain.NowMillis(),
		}))

		r := setupTwoFactorRouter(nil)
		w := performTwoFactorRequest(r, http.MethodPost, "/verify-2fa/email/send", map[string]any{
			"pre_auth_token": "preauth-send-email-1",
		})
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	})

	t.Run("401_expired_or_missing_preauth_session", func(t *testing.T) {
		_ = test.SetupTestRedis(t)
		r := setupTwoFactorRouter(nil)
		w := performTwoFactorRequest(r, http.MethodPost, "/verify-2fa/email/send", map[string]any{
			"pre_auth_token": "unknown-preauth-token",
		})
		require.Equal(t, http.StatusUnauthorized, w.Code)
	})

	t.Run("400_malformed_json", func(t *testing.T) {
		_ = test.SetupTestRedis(t)
		r := setupTwoFactorRouter(nil)
		w := performTwoFactorRequest(r, http.MethodPost, "/verify-2fa/email/send", `{bad`)
		require.Equal(t, http.StatusBadRequest, w.Code)
	})
}
