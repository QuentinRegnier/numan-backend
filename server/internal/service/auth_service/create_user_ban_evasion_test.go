package auth_service_test

import (
	"context"
	"database/sql/driver"
	"net/http"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/auth_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/compliance_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg/security"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/attestation_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/auth_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type mockSignupAttestation struct {
	res attestation_service.AttestationResult
	err error
}

func (m *mockSignupAttestation) VerifySignupAttestation(_ context.Context, _ attestation_service.AttestationRequest) (attestation_service.AttestationResult, error) {
	return m.res, m.err
}

func (m *mockSignupAttestation) MarkIOSDeviceBanned(_ context.Context, _ string) error {
	return nil
}

func baseValidSignUpInput() auth_models.SignUpInput {
	return auth_models.SignUpInput{
		Username:               "FreshUser99",
		Email:                  "fresh.user@numan.app",
		Phone:                  "+33611223344",
		PasswordHash:           "SuperSecretPass123",
		FirstName:              "Fresh",
		LastName:               "User",
		Birthdate:              "15051995",
		Gender:                 1,
		FirebaseInstallationID: "fb-inst-clean-99",
	}
}

func TestCreateUser_AntiBanEvasionBlocks(t *testing.T) {
	_ = test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(1))
	t.Setenv("NUMAN_IDENTITY_HMAC_SECRET", "signup-evasion-test-secret")
	t.Setenv("JWT_SECRET", "test-jwt-secret-key-for-signup")
	ctx := context.Background()

	t.Run("blocks_canonical_gmail_alias_of_banned_email", func(t *testing.T) {
		require.NoError(t, cache_service.AddBannedEmailHash(ctx, security.HashCanonicalEmail("evader@googlemail.com")))

		in := baseValidSignUpInput()
		in.Email = "e.v.a.d.e.r+newaccount@gmail.com"
		_, err := auth_service.CreateUser(ctx, in, "198.51.100.10")
		require.Error(t, err)
		appErr, ok := numan_error.AsAppError(err)
		require.True(t, ok)
		assert.Equal(t, http.StatusForbidden, appErr.HTTPStatus)
		assert.Equal(t, numan_error.CodeUserBanned, appErr.Code)
	})

	t.Run("blocks_banned_phone_hash", func(t *testing.T) {
		require.NoError(t, cache_service.AddBannedPhoneHash(ctx, security.HashPhoneE164("+33699001122")))

		in := baseValidSignUpInput()
		in.Phone = "+33699001122"
		_, err := auth_service.CreateUser(ctx, in, "198.51.100.10")
		require.Error(t, err)
		appErr, ok := numan_error.AsAppError(err)
		require.True(t, ok)
		assert.Equal(t, http.StatusForbidden, appErr.HTTPStatus)
		assert.Equal(t, numan_error.CodeUserBanned, appErr.Code)
	})

	t.Run("blocks_banned_firebase_installation_id", func(t *testing.T) {
		require.NoError(t, cache_service.AddBannedDeviceHash(ctx, variables.BannedDeviceTypeFirebase, security.HashDeviceToken("fb-banned-777")))

		in := baseValidSignUpInput()
		in.FirebaseInstallationID = "fb-banned-777"
		_, err := auth_service.CreateUser(ctx, in, "198.51.100.10")
		require.Error(t, err)
		appErr, ok := numan_error.AsAppError(err)
		require.True(t, ok)
		assert.Equal(t, http.StatusForbidden, appErr.HTTPStatus)
		assert.Equal(t, numan_error.CodeUserBanned, appErr.Code)
	})

	t.Run("blocks_disposable_email_domain", func(t *testing.T) {
		in := baseValidSignUpInput()
		in.Email = "tempuser@yopmail.com"
		_, err := auth_service.CreateUser(ctx, in, "198.51.100.10")
		require.Error(t, err)
		appErr, ok := numan_error.AsAppError(err)
		require.True(t, ok)
		assert.Equal(t, http.StatusBadRequest, appErr.HTTPStatus)
		assert.Equal(t, numan_error.CodeDisposableEmailBlocked, appErr.Code)
	})

	t.Run("blocks_when_attestation_provider_rejects_device", func(t *testing.T) {
		restore := attestation_service.SetDefaultProvider(&mockSignupAttestation{
			err: numan_error.NewForbidden(numan_error.CodeDeviceAttestationFailed, "Attestation refusée.", nil),
		})
		t.Cleanup(restore)

		in := baseValidSignUpInput()
		in.Platform = "android"
		_, err := auth_service.CreateUser(ctx, in, "198.51.100.10")
		require.Error(t, err)
		appErr, ok := numan_error.AsAppError(err)
		require.True(t, ok)
		assert.Equal(t, http.StatusForbidden, appErr.HTTPStatus)
		assert.Equal(t, numan_error.CodeDeviceAttestationFailed, appErr.Code)
	})

	t.Run("silent_quarantine_creates_account_without_error_on_convergent_weak_signals", func(t *testing.T) {
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return test.NewMockRows([]string{"exists"}, [][]driver.Value{{false}}), nil
		}, nil)

		restore := attestation_service.SetDefaultProvider(&mockSignupAttestation{
			res: attestation_service.AttestationResult{Verified: false},
		})
		t.Cleanup(restore)

		metaCtx := compliance_models.WithClientMeta(ctx, compliance_models.ClientMeta{
			IP:            "203.0.113.55",
			UserAgentHash: "suspicious-ua-hash",
		})
		require.NoError(t, cache_service.MarkRecentBanSubnet(metaCtx, "203.0.113.0/24", time.Hour))

		in := baseValidSignUpInput()
		in.Username = "SilentQUser1"
		in.Email = "silentq1@numan.app"
		in.Phone = "+33655443322"
		in.Platform = "android"
		in.DeviceInfo = map[string]any{"is_emulator": true}

		resp, err := auth_service.CreateUser(metaCtx, in, "203.0.113.55")
		require.NoError(t, err)
		assert.Greater(t, resp.UserID, int64(0))
		assert.Equal(t, variables.TrustScoreSilentQuarantine, resp.TrustScore)
		assert.Less(t, resp.TrustScore, variables.TrustThresholdStandard)
	})
}
