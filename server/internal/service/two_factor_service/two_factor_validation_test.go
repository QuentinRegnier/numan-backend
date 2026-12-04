package two_factor_service_test

import (
	"context"
	"database/sql/driver"
	"net/http"
	"strings"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/auth_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/two_factor_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg/security"
	repoRedis "github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/two_factor_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func assertBadRequest(t *testing.T, err error) {
	t.Helper()
	require.Error(t, err)
	var appErr *numan_error.AppError
	require.ErrorAs(t, err, &appErr)
	assert.Equal(t, http.StatusBadRequest, appErr.HTTPStatus)
	assert.Equal(t, numan_error.CodeInvalidPayload, appErr.Code)
}

func assertTwoFactorAppErrorNotDoubleWrapped(t *testing.T, err error, expectedStatus int, expectedCode string) {
	t.Helper()
	require.Error(t, err)
	appErr, ok := numan_error.AsAppError(err)
	require.True(t, ok, "expected *numan_error.AppError, got %T", err)
	assert.Equal(t, expectedStatus, appErr.HTTPStatus)
	assert.Equal(t, expectedCode, appErr.Code)
	if appErr.Unwrap() != nil {
		innerAppErr, innerIsAppErr := numan_error.AsAppError(appErr.Unwrap())
		assert.False(t, innerIsAppErr, "AppError must never double-wrap another AppError: %v", innerAppErr)
	}
}

func twoFactorUserCols() []string {
	return []string{
		"id", "username", "email", "email_verified", "phone", "phone_verified",
		"password_hash", "first_name", "last_name", "birthdate", "sex", "bio",
		"profile_picture_id", "grade", "location", "school", "work", "badges",
		"desactivated", "banned", "ban_reason", "ban_expires_at", "created_at", "updated_at",
		"two_factor_enabled", "two_factor_method", "totp_secret", "trust_score", "last_infraction_at",
	}
}

func TestTwoFactorServices_InvalidPayloads_NoRedisSideEffects(t *testing.T) {
	_ = test.SetupTestRedis(t)
	ctx := context.Background()

	initialKeys, err := repoRedis.ScanKeys(ctx, "*", 200)
	require.NoError(t, err)

	// SetupTwoFactor
	_, err = two_factor_service.SetupTwoFactor(ctx, 0, two_factor_models.SetupTwoFactorInput{Method: 1})
	assertBadRequest(t, err)
	_, err = two_factor_service.SetupTwoFactor(ctx, 1, two_factor_models.SetupTwoFactorInput{Method: 9})
	assertBadRequest(t, err)

	// ConfirmTwoFactorSetup
	assertBadRequest(t, two_factor_service.ConfirmTwoFactorSetup(ctx, 0, two_factor_models.ConfirmTwoFactorSetupInput{SetupToken: "t", Code: "123456"}))
	assertBadRequest(t, two_factor_service.ConfirmTwoFactorSetup(ctx, 1, two_factor_models.ConfirmTwoFactorSetupInput{SetupToken: " ", Code: "123456"}))
	assertBadRequest(t, two_factor_service.ConfirmTwoFactorSetup(ctx, 1, two_factor_models.ConfirmTwoFactorSetupInput{SetupToken: "t", Code: "123"}))

	// DisableTwoFactor
	assertBadRequest(t, two_factor_service.DisableTwoFactor(ctx, 0, two_factor_models.DisableTwoFactorInput{PasswordHash: "h", Method: 0}))
	assertBadRequest(t, two_factor_service.DisableTwoFactor(ctx, 1, two_factor_models.DisableTwoFactorInput{PasswordHash: "", Method: 0}))
	assertBadRequest(t, two_factor_service.DisableTwoFactor(ctx, 1, two_factor_models.DisableTwoFactorInput{PasswordHash: "h", Method: 5}))

	// DeletePasskey
	assertBadRequest(t, two_factor_service.DeletePasskey(ctx, 0, two_factor_models.DeletePasskeyInput{PasskeyID: 1}))
	assertBadRequest(t, two_factor_service.DeletePasskey(ctx, 1, two_factor_models.DeletePasskeyInput{PasskeyID: 0}))

	// GetUserPasskeys
	_, err = two_factor_service.GetUserPasskeys(ctx, 0)
	assertBadRequest(t, err)

	// SendTwoFactorEmailCode
	assertBadRequest(t, two_factor_service.SendTwoFactorEmailCode(ctx, two_factor_models.SendTwoFactorEmailInput{PreAuthToken: "  "}))

	// VerifyTwoFactorTOTP
	_, err = two_factor_service.VerifyTwoFactorTOTP(ctx, two_factor_models.VerifyTwoFactorTOTPInput{PreAuthToken: "t", Code: "12"})
	assertBadRequest(t, err)

	// VerifyTwoFactorEmail
	_, err = two_factor_service.VerifyTwoFactorEmail(ctx, two_factor_models.VerifyTwoFactorEmailInput{PreAuthToken: "", Code: "123456"})
	assertBadRequest(t, err)

	// VerifyTwoFactorPasskey
	_, err = two_factor_service.VerifyTwoFactorPasskey(ctx, two_factor_models.VerifyTwoFactorPasskeyInput{PreAuthToken: "t"})
	assertBadRequest(t, err)

	finalKeys, err := repoRedis.ScanKeys(ctx, "*", 200)
	require.NoError(t, err)
	assert.ElementsMatch(t, initialKeys, finalKeys)

	queueKeys, err := repoRedis.ScanKeys(ctx, "request_cache:q:*", 200)
	require.NoError(t, err)
	assert.Empty(t, queueKeys)
}

func TestTwoFactorServices_ErrorPropagationAndFlows(t *testing.T) {
	ctx := context.Background()
	require.NoError(t, pkg.InitSnowflake(1))

	t.Run("GetUserPasskeys and DisableTwoFactor propagate L3 DB errors without double-wrapping", func(t *testing.T) {
		test.SetupTestRedis(t)
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return nil, numan_error.New("simulated pg error")
		}, nil)

		_, errPass := two_factor_service.GetUserPasskeys(ctx, 801)
		assertTwoFactorAppErrorNotDoubleWrapped(t, errPass, http.StatusInternalServerError, numan_error.CodeDatabaseError)

		errDis := two_factor_service.DisableTwoFactor(ctx, 801, two_factor_models.DisableTwoFactorInput{
			PasswordHash: "hash",
			Method:       0,
		})
		assertTwoFactorAppErrorNotDoubleWrapped(t, errDis, http.StatusInternalServerError, numan_error.CodeDatabaseError)
	})

	t.Run("DisableTwoFactor enforces password and enqueues update on match", func(t *testing.T) {
		test.SetupTestRedis(t)
		now := domain.NowTime()
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return test.NewMockRows(twoFactorUserCols(), [][]driver.Value{{
				int64(802), "alice2fa", "a2fa@numan.app", true, "+33612345681", true,
				"correct-hash", "Alice", "TwoFA", "1995-05-15T00:00:00Z", int64(1), "Bio",
				nil, int64(0), "Paris", nil, nil, "{}",
				false, false, nil, nil, now, now,
				true, int64(variables.TwoFactorBitEmail), nil, 0.9, int64(0),
			}}), nil
		}, nil)

		errWrong := two_factor_service.DisableTwoFactor(ctx, 802, two_factor_models.DisableTwoFactorInput{
			PasswordHash: "wrong-hash",
			Method:       0,
		})
		assertTwoFactorAppErrorNotDoubleWrapped(t, errWrong, http.StatusUnauthorized, numan_error.CodeUnauthorized)

		require.NoError(t, two_factor_service.DisableTwoFactor(ctx, 802, two_factor_models.DisableTwoFactorInput{
			PasswordHash: "correct-hash",
			Method:       0,
		}))
	})

	t.Run("SetupTwoFactor and ConfirmTwoFactorSetup validate Email OTP cleanly", func(t *testing.T) {
		t.Setenv("JWT_SECRET", "unit-test-jwt-secret")
		test.SetupTestRedis(t)
		now := domain.NowTime()
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return test.NewMockRows(twoFactorUserCols(), [][]driver.Value{{
				int64(803), "setupuser", "setup@numan.app", false, "+33612345682", true,
				"hash", "Setup", "User", "1995-05-15T00:00:00Z", int64(1), "Bio",
				nil, int64(0), "Paris", nil, nil, "{}",
				false, false, nil, nil, now, now,
				false, int64(0), nil, 0.9, int64(0),
			}}), nil
		}, nil)

		setupOut, errSetup := two_factor_service.SetupTwoFactor(ctx, 803, two_factor_models.SetupTwoFactorInput{
			Method: variables.TwoFactorMethodEmail,
		})
		require.NoError(t, errSetup)
		require.NotEmpty(t, setupOut.SetupToken)

		// Wrong OTP returns 401 CodeTwoFactorInvalid without double-wrapping
		errBad := two_factor_service.ConfirmTwoFactorSetup(ctx, 803, two_factor_models.ConfirmTwoFactorSetupInput{
			SetupToken: setupOut.SetupToken,
			Code:       "000000",
		})
		assertTwoFactorAppErrorNotDoubleWrapped(t, errBad, http.StatusUnauthorized, numan_error.CodeTwoFactorInvalid)

		// Seed a known OTP hash in the PreAuthSession and confirm cleanly
		sess, errGet := cache_service.GetPreAuthSession(ctx, setupOut.SetupToken)
		require.NoError(t, errGet)
		sess.CodeHash = security.HashEmailOTP("654321")
		require.NoError(t, cache_service.SavePreAuthSession(ctx, sess))

		require.NoError(t, two_factor_service.ConfirmTwoFactorSetup(ctx, 803, two_factor_models.ConfirmTwoFactorSetupInput{
			SetupToken: setupOut.SetupToken,
			Code:       "654321",
		}))

		// Session should be deleted after confirmation
		_, errAfter := cache_service.GetPreAuthSession(ctx, setupOut.SetupToken)
		assertTwoFactorAppErrorNotDoubleWrapped(t, errAfter, http.StatusUnauthorized, numan_error.CodeTwoFactorExpired)
	})

	t.Run("VerifyTwoFactorEmail propagates expired session and completes login on cold L1/L2 session miss", func(t *testing.T) {
		t.Setenv("JWT_SECRET", "unit-test-jwt-secret")
		test.SetupTestRedis(t)
		now := domain.NowTime()

		// Missing PreAuthSession -> 401 CodeTwoFactorExpired without double-wrapping
		_, errExp := two_factor_service.VerifyTwoFactorEmail(ctx, two_factor_models.VerifyTwoFactorEmailInput{
			PreAuthToken: "non-existent-token",
			Code:         "123456",
		})
		assertTwoFactorAppErrorNotDoubleWrapped(t, errExp, http.StatusUnauthorized, numan_error.CodeTwoFactorExpired)

		// Valid login PreAuthSession with L1/L2 session miss falls back to L3 and succeeds
		require.NoError(t, cache_service.SavePreAuthSession(ctx, auth_models.PreAuthSession{
			Token:            "valid-preauth-token",
			Flow:             "login",
			UserID:           804,
			Method:           variables.TwoFactorMethodEmail,
			AvailableMethods: []int{variables.TwoFactorMethodEmail},
			CodeHash:         security.HashEmailOTP("123456"),
			LoginData: auth_models.LoginInput{
				Email:                  "login2fa@numan.app",
				PasswordHash:           "hash",
				FirebaseInstallationID: "fb-2fa-login",
			},
			IPAddresses: []string{"127.0.0.1"},
			CreatedAt:   domain.NowMillis(),
		}))

		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			if strings.Contains(query, "func_load_user") {
				return test.NewMockRows(twoFactorUserCols(), [][]driver.Value{{
					int64(804), "login2fa", "login2fa@numan.app", true, "+33612345683", true,
					"hash", "Login", "TwoFA", "1995-05-15T00:00:00Z", int64(1), "Bio",
					nil, int64(0), "Paris", nil, nil, "{}",
					false, false, nil, nil, now, now,
					true, int64(variables.TwoFactorBitEmail), nil, 0.9, int64(0),
				}}), nil
			}
			return test.NewMockRows([]string{"id"}, nil), nil
		}, nil)

		out, errVerify := two_factor_service.VerifyTwoFactorEmail(ctx, two_factor_models.VerifyTwoFactorEmailInput{
			PreAuthToken: "valid-preauth-token",
			Code:         "123456",
		})
		require.NoError(t, errVerify)
		assert.NotEmpty(t, out.JWT)
		assert.NotEmpty(t, out.MasterToken)
		assert.Equal(t, int64(804), out.UserID)
	})

	t.Run("DeletePasskey handles missing and existing passkey cleanly", func(t *testing.T) {
		test.SetupTestRedis(t)
		now := domain.NowTime()
		nowMs := domain.NowMillis()
		passkeyCols := []string{
			"id", "user_id", "credential_id", "public_key", "attestation_type",
			"aaguid", "sign_count", "device_name", "transports", "created_at", "updated_at",
		}

		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			if strings.Contains(query, "func_get_user_passkeys") {
				return test.NewMockRows(passkeyCols, [][]driver.Value{{
					int64(901), int64(805), "cred-901", []byte("pubkey-901"), "none",
					[]byte{1, 2, 3, 4}, int64(1), "MacBook", "{internal}", nowMs, nowMs,
				}}), nil
			}
			return test.NewMockRows(twoFactorUserCols(), [][]driver.Value{{
				int64(805), "passuser", "pass@numan.app", true, "+33612345684", true,
				"hash", "Pass", "User", "1995-05-15T00:00:00Z", int64(1), "Bio",
				nil, int64(0), "Paris", nil, nil, "{}",
				false, false, nil, nil, now, now,
				true, int64(variables.TwoFactorBitPasskey), nil, 0.9, int64(0),
			}}), nil
		}, nil)

		// Non-matching passkey ID -> 404
		errNotFound := two_factor_service.DeletePasskey(ctx, 805, two_factor_models.DeletePasskeyInput{PasskeyID: 999})
		assertTwoFactorAppErrorNotDoubleWrapped(t, errNotFound, http.StatusNotFound, numan_error.CodeNotFound)

		// Matching last passkey deletes cleanly and updates user bitmask via L3 load
		require.NoError(t, two_factor_service.DeletePasskey(ctx, 805, two_factor_models.DeletePasskeyInput{PasskeyID: 901}))
	})
}
