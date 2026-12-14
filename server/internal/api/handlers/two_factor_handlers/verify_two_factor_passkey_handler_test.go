package two_factor_handlers_test

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/auth_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/two_factor_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg/security"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestVerifyTwoFactorPasskeyHandler(t *testing.T) {
	t.Run("200_verifies_valid_passkey_assertion_and_returns_tokens", func(t *testing.T) {
		t.Setenv("JWT_SECRET", "test-jwt-secret-2fa-passkey")
		_ = test.SetupTestRedis(t)
		require.NoError(t, pkg.InitSnowflake(1))

		_, dbCleanup := test.SetupMockDB(t, mockTwoFactorDBQuery(42, "alice", "alice@example.com", "$2a$10$hash", "", variables.TwoFactorBitPasskey), nil)
		t.Cleanup(dbCleanup)

		pub, priv, err := ed25519.GenerateKey(nil)
		require.NoError(t, err)
		seedTestPasskey(t, 5010, 42, "cred-login-1", pub, 1)

		challenge, err := security.GenerateWebAuthnChallenge()
		require.NoError(t, err)
		require.NoError(t, cache_service.SavePreAuthSession(context.Background(), auth_models.PreAuthSession{
			Token:             "preauth-pk-1",
			Flow:              "login",
			UserID:            42,
			Method:            variables.TwoFactorMethodPasskey,
			AvailableMethods:  []int{variables.TwoFactorMethodPasskey},
			WebAuthnChallenge: challenge,
			LoginData: auth_models.LoginInput{
				FirebaseInstallationID: "fid-pk-1",
			},
			IPAddresses: []string{"127.0.0.1"},
			CreatedAt:   domain.NowMillis(),
		}))

		clientData, authData, sig := buildTestPasskeyAssertion(t, priv, challenge, 2)
		r := setupTwoFactorRouter(nil)
		w := performTwoFactorRequest(r, http.MethodPost, "/verify-2fa/passkey", map[string]any{
			"pre_auth_token": "preauth-pk-1",
			"passkey_assertion": map[string]any{
				"credential_id":      "cred-login-1",
				"client_data_json":   clientData,
				"authenticator_data": authData,
				"signature":          sig,
			},
		})
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

		var out two_factor_models.VerifyTwoFactorOutput
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		assert.NotEmpty(t, out.JWT)
		assert.NotEmpty(t, out.MasterToken)
	})

	t.Run("400_malformed_json", func(t *testing.T) {
		_ = test.SetupTestRedis(t)
		r := setupTwoFactorRouter(nil)
		w := performTwoFactorRequest(r, http.MethodPost, "/verify-2fa/passkey", `{bad`)
		require.Equal(t, http.StatusBadRequest, w.Code)
	})
}
