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

func TestVerifyTwoFactorEmailHandler(t *testing.T) {
	t.Run("200_verifies_valid_email_otp_and_returns_tokens", func(t *testing.T) {
		t.Setenv("JWT_SECRET", "test-jwt-secret-2fa-email")
		_ = test.SetupTestRedis(t)
		require.NoError(t, pkg.InitSnowflake(1))

		_, dbCleanup := test.SetupMockDB(t, mockTwoFactorDBQuery(42, "alice", "alice@example.com", "$2a$10$hash", "", variables.TwoFactorBitEmail), nil)
		t.Cleanup(dbCleanup)

		require.NoError(t, cache_service.SavePreAuthSession(context.Background(), auth_models.PreAuthSession{
			Token:            "preauth-email-1",
			Flow:             "login",
			UserID:           42,
			Method:           variables.TwoFactorMethodEmail,
			AvailableMethods: []int{variables.TwoFactorMethodEmail},
			CodeHash:         security.HashEmailOTP("123456"),
			LoginData: auth_models.LoginInput{
				FirebaseInstallationID: "fid-email-1",
			},
			IPAddresses: []string{"127.0.0.1"},
			CreatedAt:   domain.NowMillis(),
		}))

		r := setupTwoFactorRouter(nil)
		w := performTwoFactorRequest(r, http.MethodPost, "/verify-2fa/email", map[string]any{
			"pre_auth_token": "preauth-email-1",
			"code":           "123456",
		})
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

		var out two_factor_models.VerifyTwoFactorOutput
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		assert.NotEmpty(t, out.JWT)
		assert.NotEmpty(t, out.MasterToken)
	})

	t.Run("401_wrong_email_otp", func(t *testing.T) {
		_ = test.SetupTestRedis(t)
		require.NoError(t, cache_service.SavePreAuthSession(context.Background(), auth_models.PreAuthSession{
			Token:            "preauth-email-bad",
			Flow:             "login",
			UserID:           42,
			Method:           variables.TwoFactorMethodEmail,
			AvailableMethods: []int{variables.TwoFactorMethodEmail},
			CodeHash:         security.HashEmailOTP("123456"),
			CreatedAt:        domain.NowMillis(),
		}))

		r := setupTwoFactorRouter(nil)
		w := performTwoFactorRequest(r, http.MethodPost, "/verify-2fa/email", map[string]any{
			"pre_auth_token": "preauth-email-bad",
			"code":           "999999",
		})
		require.Equal(t, http.StatusUnauthorized, w.Code)
	})

	t.Run("400_malformed_json", func(t *testing.T) {
		_ = test.SetupTestRedis(t)
		r := setupTwoFactorRouter(nil)
		w := performTwoFactorRequest(r, http.MethodPost, "/verify-2fa/email", `{bad`)
		require.Equal(t, http.StatusBadRequest, w.Code)
	})
}
