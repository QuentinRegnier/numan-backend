package two_factor_handlers_test

import (
	"database/sql/driver"
	"net/http"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/stretchr/testify/require"
)

func TestDisableTwoFactorHandler(t *testing.T) {
	t.Run("200_disables_two_factor_with_valid_password_hash", func(t *testing.T) {
		_ = test.SetupTestRedis(t)
		_, dbCleanup := test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return mockTwoFactorUserRows(42, "alice", "alice@example.com", "expected-pw-hash", "", variables.TwoFactorBitEmail), nil
		}, nil)
		t.Cleanup(dbCleanup)

		r := setupTwoFactorRouter(int64(42))
		w := performTwoFactorRequest(r, http.MethodPost, "/auth/2fa/disable", map[string]any{
			"password_hash": "expected-pw-hash",
			"method":        0,
		})
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	})

	t.Run("401_wrong_password_hash", func(t *testing.T) {
		_ = test.SetupTestRedis(t)
		_, dbCleanup := test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return mockTwoFactorUserRows(42, "alice", "alice@example.com", "expected-pw-hash", "", variables.TwoFactorBitEmail), nil
		}, nil)
		t.Cleanup(dbCleanup)

		r := setupTwoFactorRouter(int64(42))
		w := performTwoFactorRequest(r, http.MethodPost, "/auth/2fa/disable", map[string]any{
			"password_hash": "wrong-hash",
			"method":        0,
		})
		require.Equal(t, http.StatusUnauthorized, w.Code)
	})

	t.Run("401_missing_userID", func(t *testing.T) {
		_ = test.SetupTestRedis(t)
		r := setupTwoFactorRouter(nil)
		w := performTwoFactorRequest(r, http.MethodPost, "/auth/2fa/disable", map[string]any{"password_hash": "x"})
		require.Equal(t, http.StatusUnauthorized, w.Code)
	})
}
