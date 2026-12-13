package anti_ban_service

import (
	"context"
	"database/sql/driver"
	"strings"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/auth_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/badge_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/compliance_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg/security"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/attestation_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type stubAttestationProvider struct {
	markedTokens []string
}

func (s *stubAttestationProvider) VerifySignupAttestation(_ context.Context, _ attestation_service.AttestationRequest) (attestation_service.AttestationResult, error) {
	return attestation_service.AttestationResult{Verified: true}, nil
}

func (s *stubAttestationProvider) MarkIOSDeviceBanned(_ context.Context, tok string) error {
	s.markedTokens = append(s.markedTokens, tok)
	return nil
}

func TestEnforceAntiEvasionOnHardBan(t *testing.T) {
	_ = test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(1))
	t.Setenv("NUMAN_IDENTITY_HMAC_SECRET", "test-secret-enforcer")

	stubAtt := &stubAttestationProvider{}
	restoreAtt := attestation_service.SetDefaultProvider(stubAtt)
	t.Cleanup(restoreAtt)

	ctx := context.Background()
	userID := int64(8001)
	now := domain.NowTime()
	certHash := security.HashCertification("federation_francaise", "LIC-BANNED-42")
	badgesJSON, err := (badge_models.UserBadges{
		"certification_federation_francaise": {
			IssuedAt: now,
			CertHash: certHash,
		},
	}).Value()
	require.NoError(t, err)

	var steganoRegistered, deviceRegistered, hwRegistered, certRegistered bool

	test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
		if strings.Contains(query, "auth.func_load_user") {
			return test.NewMockRows(
				[]string{
					"id", "username", "email", "email_verified", "phone", "phone_verified",
					"password_hash", "first_name", "last_name", "birthdate", "sex", "bio",
					"profile_picture_id", "grade", "location", "school", "work", "badges",
					"desactivated", "banned", "ban_reason", "ban_expires_at", "created_at", "updated_at",
					"two_factor_enabled", "two_factor_method", "totp_secret", "trust_score", "last_infraction_at",
				},
				[][]driver.Value{{
					userID, "baduser", "b.a.d+alias@googlemail.com", true, "+33 6 99 88 77 66", true,
					"hash", "Bad", "User", "1990-01-01T00:00:00Z", 1, "",
					nil, 0, "Paris", nil, nil, badgesJSON,
					false, true, nil, nil, now, now,
					false, 0, nil, 0.0, int64(0),
				}},
			), nil
		}
		return test.NewMockRows([]string{"ok"}, nil), nil
	}, func(query string, args []driver.NamedValue) (driver.Result, error) {
		switch {
		case strings.Contains(query, "moderation.func_register_stegano_ban"):
			steganoRegistered = true
			require.Len(t, args, 7)
			assert.Equal(t, security.HashCanonicalEmail("bad@gmail.com"), args[4].Value)
			assert.Equal(t, security.HashPhoneE164("+33699887766"), args[5].Value)
			assert.NotNil(t, args[6].Value)
		case strings.Contains(query, "moderation.func_register_banned_device"):
			if args[1].Value == variables.BannedDeviceTypeFirebase {
				deviceRegistered = true
			}
			if args[1].Value == variables.BannedDeviceTypeHardware {
				hwRegistered = true
			}
		case strings.Contains(query, "moderation.func_register_banned_certification"):
			certRegistered = true
			assert.Equal(t, certHash, args[0].Value)
		}
		return driver.RowsAffected(1), nil
	})

	sessions := []auth_models.SessionsPayload{
		{
			ID:                     9001,
			UserID:                 userID,
			FirebaseInstallationID: "fb-banned-device-1",
			IPHistory:              []string{"203.0.113.42"},
			DeviceInfo: map[string]any{
				"device_check_token": "apple-dc-tok-1",
				"hardware_id_hash":   "android-hw-99",
			},
		},
	}

	report := EnforceAntiEvasionOnHardBan(ctx, userID, "A:8001", "Violation grave", 123, sessions)

	assert.True(t, steganoRegistered)
	assert.True(t, deviceRegistered)
	assert.True(t, hwRegistered)
	assert.True(t, certRegistered)
	assert.Equal(t, 1, report.BannedDeviceCount)
	assert.Equal(t, 1, report.BannedCertCount)
	assert.Equal(t, 1, report.DeviceCheckMarkedCount)
	assert.Equal(t, []string{"apple-dc-tok-1"}, stubAtt.markedTokens)

	// Verify O(1) Redis L1 blacklists
	assert.True(t, cache_service.IsEmailHashBannedCascade(ctx, security.HashCanonicalEmail("bad@gmail.com")))
	assert.True(t, cache_service.IsPhoneHashBannedCascade(ctx, security.HashPhoneE164("+33699887766")))
	assert.True(t, cache_service.IsDeviceHashBannedCascade(ctx, variables.BannedDeviceTypeFirebase, security.HashDeviceToken("fb-banned-device-1")))
	assert.True(t, cache_service.IsDeviceHashBannedCascade(ctx, variables.BannedDeviceTypeHardware, security.HashDeviceToken("android-hw-99")))
	assert.True(t, cache_service.IsCertificationHashBannedCascade(ctx, certHash))
	assert.True(t, cache_service.HasRecentBanOnSubnet(ctx, "203.0.113.0/24"))
}

func TestEvaluateSignupRisk_SilentQuarantineAndNoRawIPBlock(t *testing.T) {
	_ = test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(1))

	ctx := compliance_models.WithClientMeta(context.Background(), compliance_models.ClientMeta{
		IP:            "198.51.100.77",
		UserAgentHash: "ua-hash-123",
	})

	// 1. Single weak signal (recent ban on subnet alone = 35 < 60) + web ephemeral device (20) = 55 < 60 -> MUST NOT trigger quarantine
	require.NoError(t, cache_service.MarkRecentBanSubnet(ctx, "198.51.100.0/24", time.Hour))
	resLow := EvaluateSignupRisk(ctx, 1001, "198.51.100.77", auth_models.SignUpInput{Platform: "web"}, attestation_service.AttestationResult{Verified: true})
	assert.False(t, resLow.ShouldSilentQuarantine)
	assert.Equal(t, variables.SignupRiskScoreRecentBanSubnet+variables.SignupRiskScoreWebNoHardwareAttest, resLow.RiskScore)

	// 2. Convergent weak signals (recent ban on subnet 35 + suspicious emulator 25 = 60 >= 60) -> silent quarantine!
	resHigh := EvaluateSignupRisk(ctx, 1002, "198.51.100.77", auth_models.SignUpInput{
		Platform: "android",
		DeviceInfo: map[string]any{
			"is_emulator": true,
		},
	}, attestation_service.AttestationResult{Verified: false})
	assert.True(t, resHigh.ShouldSilentQuarantine)
	assert.GreaterOrEqual(t, resHigh.RiskScore, variables.SignupRiskQuarantineThreshold)
	assert.Contains(t, resHigh.Signals, "recent_hard_ban_same_subnet")
	assert.Contains(t, resHigh.Signals, "suspicious_device_environment")

	// 3. RaiseModerationEvasionAlert enqueues ticket in admin queue
	reportID := RaiseModerationEvasionAlert(ctx, 1002, resHigh.RiskScore, resHigh.Signals, "unit_test")
	require.Greater(t, reportID, int64(0))
	ticket, err := cache_service.GetModerationTicket(ctx, reportID)
	require.NoError(t, err)
	assert.Equal(t, int64(1002), ticket.TargetID)
	assert.Equal(t, variables.ReportStatePending, ticket.State)
}

func TestCheckMediaAgainstBannedUsers_PDQMatchQuarantinesAccount(t *testing.T) {
	_ = test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(1))
	ctx := context.Background()

	newUserID := int64(9501)
	bannedUserID := int64(7001)
	mediaID := int64(5001)
	blobID := int64(6001)

	require.NoError(t, redis.UsersLite.SetObject(ctx, newUserID, lite_models.UserLiteRequest{
		ID:         newUserID,
		Username:   "evader_new",
		TrustScore: 0.45,
	}))

	pdqA := make([]byte, 32)
	pdqB := make([]byte, 32)
	pdqA[0] = 0xFF
	pdqB[0] = 0xFE // Hamming distance = 1 (<= 31)

	test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
		switch {
		case strings.Contains(query, "content.get_media("):
			return test.NewMockRows(
				[]string{"id", "owner_id", "blob_id", "storage_path", "visibility", "created_at", "updated_at"},
				[][]driver.Value{{mediaID, newUserID, blobID, "media/a.avif", int16(1), int64(1000), int64(1000)}},
			), nil
		case strings.Contains(query, "content.func_get_media_visual_index_by_blob"):
			return test.NewMockRows(
				[]string{"blob_id", "sha256", "pdq_hash", "pdq_quality", "algo_version", "index_status", "orb_keypoints_count", "orb_feature_path", "retry_count", "last_error", "indexed_at", "updated_at"},
				[][]driver.Value{{blobID, strings.Repeat("a", 64), pdqA, int16(90), "pdq-v1", int16(1), 0, "", int16(0), "", int64(1000), int64(1000)}},
			), nil
		case strings.Contains(query, "content.func_list_banned_user_media_pdq"):
			return test.NewMockRows(
				[]string{"blob_id", "owner_id", "sha256", "pdq_hash"},
				[][]driver.Value{{int64(6002), bannedUserID, strings.Repeat("b", 64), pdqB}},
			), nil
		}
		return test.NewMockRows([]string{"ok"}, nil), nil
	}, nil)

	match, err := CheckMediaAgainstBannedUsers(ctx, newUserID, mediaID)
	require.NoError(t, err)
	assert.True(t, match.Matched)
	assert.Equal(t, bannedUserID, match.MatchedBannedUserID)
	assert.Equal(t, 1, match.PDQHammingDistance)
	assert.Greater(t, match.AlertReportID, int64(0))

	// UserLite TrustScore should have been silently downgraded to quarantine
	updatedLite, errLite := cache_service.GetUserLite(ctx, newUserID)
	require.NoError(t, errLite)
	assert.Equal(t, variables.TrustScoreSilentQuarantine, updatedLite.TrustScore)
	assert.Less(t, updatedLite.TrustScore, variables.TrustThresholdStandard)
}
