package two_factor_handlers_test

import (
	"crypto/ed25519"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/two_factor_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGetPasskeysHandler(t *testing.T) {
	t.Run("200_returns_user_passkeys_from_L1", func(t *testing.T) {
		_ = test.SetupTestRedis(t)
		pub, _, err := ed25519.GenerateKey(nil)
		require.NoError(t, err)
		seedTestPasskey(t, 5002, 42, "cred-list-1", pub, 1)

		r := setupTwoFactorRouter(int64(42))
		w := performTwoFactorRequest(r, http.MethodGet, "/auth/passkeys", nil)
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

		var out two_factor_models.GetPasskeysOutput
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		require.Len(t, out.Passkeys, 1)
		assert.Equal(t, int64(5002), out.Passkeys[0].ID)
	})

	t.Run("401_missing_userID", func(t *testing.T) {
		_ = test.SetupTestRedis(t)
		r := setupTwoFactorRouter(nil)
		w := performTwoFactorRequest(r, http.MethodGet, "/auth/passkeys", nil)
		require.Equal(t, http.StatusUnauthorized, w.Code)
	})
}
