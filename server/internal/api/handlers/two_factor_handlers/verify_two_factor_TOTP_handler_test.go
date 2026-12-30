package two_factor_handlers_test

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/auth_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/two_factor_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg/security"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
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

		// PreAuth must be deleted, session & user auth must be hydrated in L1, timeline initialized on UserTimeline.
		_, errPre := cache_service.GetPreAuthSession(context.Background(), "preauth-totp-1")
		assert.Error(t, errPre)
		sess, errSess := cache_service.LoadSessionFromCache(context.Background(), 42, "fid-totp-1", "")
		require.NoError(t, errSess)
		assert.Equal(t, out.MasterToken, sess.MasterToken)
		tlExists, errTl := redis.UserTimeline.ExistsInt64(context.Background(), 42)
		require.NoError(t, errTl)
		assert.True(t, tlExists)
	})

	t.Run("200_warm_l1_preserves_existing_session_and_timeline", func(t *testing.T) {
		t.Setenv("JWT_SECRET", "test-jwt-secret-2fa-totp-warm")
		_ = test.SetupTestRedis(t)
		require.NoError(t, pkg.InitSnowflake(1))
		ctx := context.Background()

		secret, err := security.GenerateTOTPSecret()
		require.NoError(t, err)
		code := generateTestTOTPCode(t, secret, domain.NowTime())

		// Seed warm L1 (UserAuth, Session, UsersLite, non-empty UserTimeline) — no DB required.
		require.NoError(t, cache_service.SetUserAuthInCache(ctx, auth_models.UserPayload{
			ID:               77,
			Username:         "bob",
			Email:            "bob@example.com",
			TwoFactorEnabled: true,
			TwoFactorMethod:  variables.TwoFactorBitTOTP,
			TOTPSecret:       secret,
		}))
		require.NoError(t, cache_service.SetSessionInCache(ctx, auth_models.SessionsPayload{
			ID:                     9001,
			UserID:                 77,
			MasterToken:            "old-master",
			FirebaseInstallationID: "fid-warm-1",
			IPHistory:              []string{"10.0.0.1"},
			CreatedAt:              domain.NowMillis(),
			ExpiresAt:              domain.NowMillis() + 60000,
		}))
		require.NoError(t, cache_service.UpdateUserLiteInSpeedCache(ctx, lite_models.UserLiteRequest{
			ID:       77,
			Username: "bob",
		}))
		require.NoError(t, cache_service.AddPostToUserProfile(ctx, 77, 555, float64(domain.NowMillis())))

		require.NoError(t, cache_service.SavePreAuthSession(ctx, auth_models.PreAuthSession{
			Token:            "preauth-totp-warm",
			Flow:             "login",
			UserID:           77,
			Method:           variables.TwoFactorMethodTOTP,
			AvailableMethods: []int{variables.TwoFactorMethodTOTP},
			TempTOTPSecret:   secret,
			LoginData: auth_models.LoginInput{
				FirebaseInstallationID: "fid-warm-1",
			},
			IPAddresses: []string{"127.0.0.1"},
			CreatedAt:   domain.NowMillis(),
		}))

		r := setupTwoFactorRouter(nil)
		w := performTwoFactorRequest(r, http.MethodPost, "/verify-2fa/totp", map[string]any{
			"pre_auth_token": "preauth-totp-warm",
			"code":           code,
		})
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

		var out two_factor_models.VerifyTwoFactorOutput
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		assert.Equal(t, int64(77), out.UserID)

		// Existing session ID & IP history must be preserved and updated with new IP.
		sess, errSess := cache_service.LoadSessionFromCache(ctx, 77, "fid-warm-1", "")
		require.NoError(t, errSess)
		assert.Equal(t, int64(9001), sess.ID)
		assert.Equal(t, []string{"10.0.0.1", "127.0.0.1"}, sess.IPHistory)
		assert.Equal(t, out.MasterToken, sess.MasterToken)

		// Existing non-empty timeline must NOT have __EMPTY__ marker injected.
		postIDs, errTl := cache_service.GetTopUserPostIDs(ctx, 77, 0, 10)
		require.NoError(t, errTl)
		assert.Equal(t, []int64{555}, postIDs)
	})

	t.Run("403_replayed_totp_code_preserves_preauth_session", func(t *testing.T) {
		t.Setenv("JWT_SECRET", "test-jwt-secret-2fa-totp-replay")
		_ = test.SetupTestRedis(t)
		require.NoError(t, pkg.InitSnowflake(1))
		ctx := context.Background()

		secret, err := security.GenerateTOTPSecret()
		require.NoError(t, err)
		code := generateTestTOTPCode(t, secret, domain.NowTime())

		_, dbCleanup := test.SetupMockDB(t, mockTwoFactorDBQuery(42, "alice", "alice@example.com", "$2a$10$hash", secret, variables.TwoFactorBitTOTP), nil)
		t.Cleanup(dbCleanup)

		seedPreAuth := func(tok string) {
			require.NoError(t, cache_service.SavePreAuthSession(ctx, auth_models.PreAuthSession{
				Token:            tok,
				Flow:             "login",
				UserID:           42,
				Method:           variables.TwoFactorMethodTOTP,
				AvailableMethods: []int{variables.TwoFactorMethodTOTP},
				TempTOTPSecret:   secret,
				LoginData:        auth_models.LoginInput{FirebaseInstallationID: "fid-replay"},
				IPAddresses:      []string{"127.0.0.1"},
				CreatedAt:        domain.NowMillis(),
			}))
		}
		seedPreAuth("preauth-replay-1")
		seedPreAuth("preauth-replay-2")

		r := setupTwoFactorRouter(nil)
		w1 := performTwoFactorRequest(r, http.MethodPost, "/verify-2fa/totp", map[string]any{
			"pre_auth_token": "preauth-replay-1",
			"code":           code,
		})
		require.Equal(t, http.StatusOK, w1.Code, "body=%s", w1.Body.String())

		// Replay same code on second preAuth token -> 403 and preauth-replay-2 remains intact.
		w2 := performTwoFactorRequest(r, http.MethodPost, "/verify-2fa/totp", map[string]any{
			"pre_auth_token": "preauth-replay-2",
			"code":           code,
		})
		require.Equal(t, http.StatusForbidden, w2.Code, "body=%s", w2.Body.String())

		stillPresent, errGet := cache_service.GetPreAuthSession(ctx, "preauth-replay-2")
		require.NoError(t, errGet)
		assert.Equal(t, "preauth-replay-2", stillPresent.Token)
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
