package two_factor_handlers_test

import (
	"context"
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

func TestVerifyTwoFactorTOTPHandler(t *testing.T) {
	t.Run("200_verifies_valid_totp_code_and_returns_tokens", func(t *testing.T) {
		t.Setenv("JWT_SECRET", "test-jwt-secret-2fa-totp")
		_ = test.SetupTestRedis(t)
		require.NoError(t, pkg.InitSnowflake(1))

		secret, err := security.GenerateTOTPSecret()
		require.NoError(t, err)
		code := generateTestTOTPCode(t, secret, domain.NowTime())

		_, dbCleanup := test.SetupMockDB(t, mockTwoFactorDBQuery(42, "alice", "alice@example.com", "$2a$10$hash", secret, variables.TwoFactorBitTOTP), nil)
		t.Cleanup(dbCleanup)

		require.NoError(t, cache_service.SavePreAuthSession(context.Background(), auth_models.PreAuthSession{
			Token:            "preauth-totp-1",
			Flow:             "login",
			UserID:           42,
			Method:           variables.TwoFactorMethodTOTP,
			AvailableMethods: []int{variables.TwoFactorMethodTOTP},
			TempTOTPSecret:   secret,
			LoginData: auth_models.LoginInput{
				FirebaseInstallationID: "fid-totp-1",
			},
			IPAddresses: []string{"127.0.0.1"},
			CreatedAt:   domain.NowMillis(),
		}))

		r := setupTwoFactorRouter(nil)
		w := performTwoFactorRequest(r, http.MethodPost, "/verify-2fa/totp", map[string]any{
			"pre_auth_token": "preauth-totp-1",
			"code":           code,
		})
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

		var out two_factor_models.VerifyTwoFactorOutput
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		assert.NotEmpty(t, out.JWT)
		assert.NotEmpty(t, out.MasterToken)
	})

	t.Run("401_invalid_totp_code", func(t *testing.T) {
		_ = test.SetupTestRedis(t)
		secret, err := security.GenerateTOTPSecret()
		require.NoError(t, err)
		_, dbCleanup := test.SetupMockDB(t, mockTwoFactorDBQuery(42, "alice", "alice@example.com", "$2a$10$hash", secret, variables.TwoFactorBitTOTP), nil)
		t.Cleanup(dbCleanup)

		require.NoError(t, cache_service.SavePreAuthSession(context.Background(), auth_models.PreAuthSession{
			Token:            "preauth-totp-bad",
			Flow:             "login",
			UserID:           42,
			Method:           variables.TwoFactorMethodTOTP,
			AvailableMethods: []int{variables.TwoFactorMethodTOTP},
			CreatedAt:        domain.NowMillis(),
		}))

		r := setupTwoFactorRouter(nil)
		w := performTwoFactorRequest(r, http.MethodPost, "/verify-2fa/totp", map[string]any{
			"pre_auth_token": "preauth-totp-bad",
			"code":           "000000",
		})
		require.Equal(t, http.StatusUnauthorized, w.Code)
	})

	t.Run("400_malformed_json", func(t *testing.T) {
		_ = test.SetupTestRedis(t)
		r := setupTwoFactorRouter(nil)
		w := performTwoFactorRequest(r, http.MethodPost, "/verify-2fa/totp", `{bad`)
		require.Equal(t, http.StatusBadRequest, w.Code)
	})
}
