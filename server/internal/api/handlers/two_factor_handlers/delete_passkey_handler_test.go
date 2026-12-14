package two_factor_handlers_test

import (
	"crypto/ed25519"
	"database/sql/driver"
	"net/http"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/stretchr/testify/require"
)

func TestDeletePasskeyHandler(t *testing.T) {
	t.Run("200_deletes_user_passkey", func(t *testing.T) {
		_ = test.SetupTestRedis(t)
		_, dbCleanup := test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return mockTwoFactorUserRows(42, "alice", "alice@example.com", "$2a$10$hash", "", variables.TwoFactorBitPasskey), nil
		}, nil)
		t.Cleanup(dbCleanup)

		pub, _, err := ed25519.GenerateKey(nil)
		require.NoError(t, err)
		seedTestPasskey(t, 5001, 42, "cred-delete-1", pub, 1)

		r := setupTwoFactorRouter(int64(42))
		w := performTwoFactorRequest(r, http.MethodDelete, "/auth/passkeys", map[string]any{
			"passkey_id": 5001,
		})
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	})

	t.Run("404_passkey_not_found", func(t *testing.T) {
		_ = test.SetupTestRedis(t)
		pub, _, err := ed25519.GenerateKey(nil)
		require.NoError(t, err)
		seedTestPasskey(t, 5001, 42, "cred-delete-2", pub, 1)

		r := setupTwoFactorRouter(int64(42))
		w := performTwoFactorRequest(r, http.MethodDelete, "/auth/passkeys", map[string]any{
			"passkey_id": 99999,
		})
		require.Equal(t, http.StatusNotFound, w.Code)
	})

	t.Run("401_missing_userID", func(t *testing.T) {
		_ = test.SetupTestRedis(t)
		r := setupTwoFactorRouter(nil)
		w := performTwoFactorRequest(r, http.MethodDelete, "/auth/passkeys", map[string]any{"passkey_id": 5001})
		require.Equal(t, http.StatusUnauthorized, w.Code)
	})
}
