package gdpr_service_test

import (
	"context"
	"crypto/hmac"
	"crypto/sha1"
	"database/sql/driver"
	"encoding/base32"
	"encoding/binary"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/auth_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/compliance_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/gdpr_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg/security"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/compliance_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/gdpr_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func mockUserRowsWith2FA(userID int64, username, email, pwHash string, twoFAEnabled bool, twoFAMethod int, totpSecret string) driver.Rows {
	now := time.Now().UTC()
	cols := []string{
		"id", "username", "email", "email_verified", "phone", "phone_verified",
		"password_hash", "first_name", "last_name", "birthdate", "sex", "bio",
		"profile_picture_id", "grade", "location", "school", "work", "badges",
		"desactivated", "banned", "ban_reason", "ban_expires_at", "created_at", "updated_at",
		"two_factor_enabled", "two_factor_method", "totp_secret",
		"trust_score", "last_infraction_at",
	}
	var secretVal driver.Value
	if totpSecret != "" {
		secretVal = totpSecret
	}
	return test.NewMockRows(cols, [][]driver.Value{{
		userID, username, email, true, "+33600000000", true,
		pwHash, "Alice", "Dupont", "1995-01-01T00:00:00Z", int64(1), "bio",
		nil, int64(0), "Paris", "", "", []byte("{}"),
		false, false, nil, nil, now, now,
		twoFAEnabled, int64(twoFAMethod), secretVal,
		float64(0.9), int64(0),
	}})
}

func generateTestTOTPCode(t *testing.T, base32Secret string, now time.Time) string {
	t.Helper()
	key, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(strings.ToUpper(base32Secret))
	require.NoError(t, err)
	counter := uint64(now.UTC().Unix() / 30)
	buf := make([]byte, 8)
	binary.BigEndian.PutUint64(buf, counter)
	mac := hmac.New(sha1.New, key)
	mac.Write(buf)
	sum := mac.Sum(nil)
	offset := sum[len(sum)-1] & 0x0f
	binCode := (int(sum[offset])&0x7f)<<24 |
		(int(sum[offset+1])&0xff)<<16 |
		(int(sum[offset+2])&0xff)<<8 |
		(int(sum[offset+3]) & 0xff)
	return fmt.Sprintf("%06d", binCode%1000000)
}

func mockUserRows(userID int64, username, email, pwHash string) driver.Rows {
	return mockUserRowsWith2FA(userID, username, email, pwHash, false, 0, "")
}

func TestRequestAccountDeletionService_GraceAndImmediateAndErrors(t *testing.T) {
	ctx := context.Background()
	test.SetupTestRedis(t)

	origGrace := variables.AccountDeletionGracePeriod
	t.Cleanup(func() { variables.AccountDeletionGracePeriod = origGrace })

	t.Run("rejects invalid password hash", func(t *testing.T) {
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			if strings.Contains(query, "auth.func_load_user") {
				return mockUserRows(42, "alice", "alice@numan.test", "correct-hash"), nil
			}
			return test.NewMockRows(nil, nil), nil
		}, nil)

		_, err := gdpr_service.RequestAccountDeletionService(ctx, 42, gdpr_models.DeleteAccountRequestInput{
			PasswordHash:           "wrong-hash",
			AcknowledgeDMRetention: true,
		})
		require.Error(t, err)
		appErr, ok := numan_error.AsAppError(err)
		require.True(t, ok)
		assert.Equal(t, numan_error.CodeUnauthorized, appErr.Code)
	})

	t.Run("creates GRACE_PERIOD request and immediately deactivates + revokes sessions", func(t *testing.T) {
		variables.AccountDeletionGracePeriod = 7 * 24 * time.Hour
		var sawInsert, sawDeact, sawDelSess bool

		test.SetupMockDB(t,
			func(query string, args []driver.NamedValue) (driver.Rows, error) {
				if strings.Contains(query, "auth.func_load_user") {
					return mockUserRows(42, "alice", "alice@numan.test", "correct-hash"), nil
				}
				return test.NewMockRows(nil, nil), nil
			},
			func(query string, args []driver.NamedValue) (driver.Result, error) {
				switch {
				case strings.Contains(query, "INSERT INTO compliance.erasure_requests"):
					sawInsert = true
				case strings.Contains(query, "UPDATE auth.users SET desactivated"):
					sawDeact = true
				case strings.Contains(query, "DELETE FROM auth.sessions"):
					sawDelSess = true
				}
				return driver.RowsAffected(2), nil
			},
		)

		out, err := gdpr_service.RequestAccountDeletionService(ctx, 42, gdpr_models.DeleteAccountRequestInput{
			PasswordHash:           "correct-hash",
			AcknowledgeDMRetention: true,
			Reason:                 "leaving platform",
		})
		require.NoError(t, err)
		assert.True(t, sawInsert)
		assert.True(t, sawDeact)
		assert.True(t, sawDelSess)
		assert.Equal(t, compliance_models.ErasureStateGracePeriod, out.State)
		assert.False(t, out.Immediate)
		assert.Greater(t, out.GraceUntilMs, out.RequestedAt)
	})

	t.Run("supports AccountDeletionGracePeriod == 0s for immediate execution", func(t *testing.T) {
		variables.AccountDeletionGracePeriod = 0
		test.SetupMockDB(t,
			func(query string, args []driver.NamedValue) (driver.Rows, error) {
				if strings.Contains(query, "auth.func_load_user") {
					return mockUserRows(42, "alice", "alice@numan.test", "correct-hash"), nil
				}
				return test.NewMockRows(nil, nil), nil
			},
			func(query string, args []driver.NamedValue) (driver.Result, error) {
				return driver.RowsAffected(1), nil
			},
		)

		out, err := gdpr_service.RequestAccountDeletionService(ctx, 42, gdpr_models.DeleteAccountRequestInput{
			PasswordHash:           "correct-hash",
			AcknowledgeDMRetention: true,
		})
		require.NoError(t, err)
		assert.Equal(t, compliance_models.ErasureStateRequested, out.State)
		assert.True(t, out.Immediate)
		assert.Equal(t, out.RequestedAt, out.GraceUntilMs)
	})

	t.Run("2FA re-auth rejects wrong TOTP code with 401 and no side effects", func(t *testing.T) {
		totpSecret, errSec := security.GenerateTOTPSecret()
		require.NoError(t, errSec)
		var sawWrite bool
		test.SetupMockDB(t,
			func(query string, args []driver.NamedValue) (driver.Rows, error) {
				if strings.Contains(query, "auth.func_load_user") {
					return mockUserRowsWith2FA(42, "alice", "alice@numan.test", "correct-hash", true, variables.TwoFactorBitTOTP, totpSecret), nil
				}
				return test.NewMockRows(nil, nil), nil
			},
			func(query string, args []driver.NamedValue) (driver.Result, error) {
				sawWrite = true
				return driver.RowsAffected(1), nil
			},
		)

		_, err := gdpr_service.RequestAccountDeletionService(ctx, 42, gdpr_models.DeleteAccountRequestInput{
			TwoFactorCode:          "000000",
			AcknowledgeDMRetention: true,
		})
		require.Error(t, err)
		appErr, ok := numan_error.AsAppError(err)
		require.True(t, ok)
		assert.Equal(t, http.StatusUnauthorized, appErr.HTTPStatus)
		assert.Equal(t, numan_error.CodeTwoFactorInvalid, appErr.Code)
		assert.False(t, sawWrite, "must not create erasure request, deactivate account, or revoke sessions on invalid 2FA code")
	})

	t.Run("2FA re-auth succeeds with valid TOTP code and blocks replay", func(t *testing.T) {
		totpSecret, errSec := security.GenerateTOTPSecret()
		require.NoError(t, errSec)
		validCode := generateTestTOTPCode(t, totpSecret, domain.NowTime())

		test.SetupMockDB(t,
			func(query string, args []driver.NamedValue) (driver.Rows, error) {
				if strings.Contains(query, "auth.func_load_user") {
					return mockUserRowsWith2FA(43, "bob", "bob@numan.test", "correct-hash", true, variables.TwoFactorBitTOTP, totpSecret), nil
				}
				return test.NewMockRows(nil, nil), nil
			},
			func(query string, args []driver.NamedValue) (driver.Result, error) {
				return driver.RowsAffected(1), nil
			},
		)

		out, err := gdpr_service.RequestAccountDeletionService(ctx, 43, gdpr_models.DeleteAccountRequestInput{
			TwoFactorCode:          validCode,
			AcknowledgeDMRetention: true,
		})
		require.NoError(t, err)
		assert.Greater(t, out.RequestID, int64(0))

		// Replaying the exact same TOTP code must be rejected with 401
		_, errReplay := gdpr_service.RequestAccountDeletionService(ctx, 43, gdpr_models.DeleteAccountRequestInput{
			TwoFactorCode:          validCode,
			AcknowledgeDMRetention: true,
		})
		require.Error(t, errReplay)
		appErr, ok := numan_error.AsAppError(errReplay)
		require.True(t, ok)
		assert.Equal(t, http.StatusUnauthorized, appErr.HTTPStatus)
	})

	t.Run("2FA re-auth verifies L1 email OTP code", func(t *testing.T) {
		const uid int64 = 44
		rawCode, codeHash, errOTP := security.GenerateEmailOTP()
		require.NoError(t, errOTP)
		require.NoError(t, cache_service.SavePreAuthSession(ctx, auth_models.PreAuthSession{
			Token:     strconv.FormatInt(uid, 10),
			Flow:      "reauth",
			UserID:    uid,
			Method:    variables.TwoFactorMethodEmail,
			CodeHash:  codeHash,
			CreatedAt: domain.NowMillis(),
		}))

		test.SetupMockDB(t,
			func(query string, args []driver.NamedValue) (driver.Rows, error) {
				if strings.Contains(query, "auth.func_load_user") {
					return mockUserRowsWith2FA(uid, "carol", "carol@numan.test", "correct-hash", true, variables.TwoFactorBitEmail, ""), nil
				}
				return test.NewMockRows(nil, nil), nil
			},
			func(query string, args []driver.NamedValue) (driver.Result, error) {
				return driver.RowsAffected(1), nil
			},
		)

		// Wrong code -> 401
		_, errWrong := gdpr_service.RequestAccountDeletionService(ctx, uid, gdpr_models.DeleteAccountRequestInput{
			TwoFactorCode:          "999999",
			AcknowledgeDMRetention: true,
		})
		require.Error(t, errWrong)
		appErr, ok := numan_error.AsAppError(errWrong)
		require.True(t, ok)
		assert.Equal(t, http.StatusUnauthorized, appErr.HTTPStatus)

		// Valid code -> 200
		out, errOK := gdpr_service.RequestAccountDeletionService(ctx, uid, gdpr_models.DeleteAccountRequestInput{
			TwoFactorCode:          rawCode,
			AcknowledgeDMRetention: true,
		})
		require.NoError(t, errOK)
		assert.Greater(t, out.RequestID, int64(0))
	})

	t.Run("rejects 2FA code with 401 when user has TwoFactorEnabled == false", func(t *testing.T) {
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			if strings.Contains(query, "auth.func_load_user") {
				return mockUserRowsWith2FA(45, "dave", "dave@numan.test", "correct-hash", false, 0, ""), nil
			}
			return test.NewMockRows(nil, nil), nil
		}, nil)

		_, err := gdpr_service.RequestAccountDeletionService(ctx, 45, gdpr_models.DeleteAccountRequestInput{
			TwoFactorCode:          "123456",
			AcknowledgeDMRetention: true,
		})
		require.Error(t, err)
		appErr, ok := numan_error.AsAppError(err)
		require.True(t, ok)
		assert.Equal(t, http.StatusUnauthorized, appErr.HTTPStatus)
		assert.Equal(t, numan_error.CodeUnauthorized, appErr.Code)
	})
}

func TestCancelAndStatusDeletionServices(t *testing.T) {
	ctx := context.Background()
	cols := []string{
		"id", "user_id", "email_sha256", "request_type", "state", "grace_until_ms", "requested_by",
		"reason", "progress_json", "report_json", "last_error", "created_at", "updated_at", "completed_at",
	}
	emailHash := strings.Repeat("c", 64)

	t.Run("CancelAccountDeletionService cancels active grace request and reactivates user", func(t *testing.T) {
		var sawReactivate bool
		test.SetupMockDB(t,
			func(query string, args []driver.NamedValue) (driver.Rows, error) {
				if strings.Contains(query, "SET state = 'CANCELED'") {
					return test.NewMockRows(cols, [][]driver.Value{{
						int64(7001), int64(42), emailHash, int64(0), "CANCELED", domain.NowMillis() + 3600000, int64(42),
						"", []byte(`{}`), []byte(`{}`), "", domain.NowMillis(), domain.NowMillis(), int64(0),
					}}), nil
				}
				if strings.Contains(query, "auth.func_load_user") {
					return mockUserRows(42, "alice", "alice@numan.test", "pw"), nil
				}
				return test.NewMockRows(nil, nil), nil
			},
			func(query string, args []driver.NamedValue) (driver.Result, error) {
				if strings.Contains(query, "UPDATE auth.users SET desactivated") {
					sawReactivate = true
				}
				return driver.RowsAffected(1), nil
			},
		)

		out, err := gdpr_service.CancelAccountDeletionService(ctx, 42, gdpr_models.CancelDeletionInput{Reason: "staying"})
		require.NoError(t, err)
		assert.True(t, sawReactivate)
		assert.Equal(t, compliance_models.ErasureStateCanceled, out.State)
	})

	t.Run("CancelAccountDeletionService returns conflict when not cancelable", func(t *testing.T) {
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return test.NewMockRows(cols, nil), nil
		}, nil)

		_, err := gdpr_service.CancelAccountDeletionService(ctx, 42, gdpr_models.CancelDeletionInput{})
		require.Error(t, err)
		appErr, ok := numan_error.AsAppError(err)
		require.True(t, ok)
		assert.Equal(t, numan_error.CodeErasureNotCancelable, appErr.Code)
	})

	t.Run("GetDeletionStatusService returns status with CanCancel=true during grace", func(t *testing.T) {
		future := domain.NowMillis() + 600000
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return test.NewMockRows(cols, [][]driver.Value{{
				int64(7001), int64(42), emailHash, int64(0), "GRACE_PERIOD", future, int64(42),
				"", []byte(`{}`), []byte(`{}`), "", domain.NowMillis(), domain.NowMillis(), int64(0),
			}}), nil
		}, nil)

		out, err := gdpr_service.GetDeletionStatusService(ctx, 42)
		require.NoError(t, err)
		assert.True(t, out.HasRequest)
		assert.True(t, out.CanCancel)
		assert.Equal(t, int64(7001), out.RequestID)
	})
}

func TestAdminGDPRServices_ForceErasure_RequisitionExport_Replay(t *testing.T) {
	ctx := context.Background()
	test.SetupTestRedis(t)

	t.Run("AdminForceErasureService audits and creates immediate GDPR_ART17_IMMEDIATE request", func(t *testing.T) {
		var sawAudit, sawErasure bool
		test.SetupMockDB(t,
			func(query string, args []driver.NamedValue) (driver.Rows, error) {
				if strings.Contains(query, "auth.func_load_user") {
					return mockUserRows(42, "alice", "alice@numan.test", "pw"), nil
				}
				return test.NewMockRows(nil, nil), nil
			},
			func(query string, args []driver.NamedValue) (driver.Result, error) {
				if strings.Contains(query, "compliance.vault_access_audit") {
					sawAudit = true
				}
				if strings.Contains(query, "compliance.erasure_requests") {
					sawErasure = true
				}
				return driver.RowsAffected(1), nil
			},
		)

		out, err := gdpr_service.AdminForceErasureService(ctx, 1, gdpr_models.AdminForceErasureInput{
			UserID:        42,
			LegalBasisRef: "CNIL-ART17-2026-01",
			Reason:        "Direct DPO erasure",
		})
		require.NoError(t, err)
		assert.True(t, sawAudit)
		assert.True(t, sawErasure)
		assert.Equal(t, compliance_models.ErasureStateRequested, out.State)
	})

	t.Run("AdminExportRequisitionService audits and decrypts AES-256-GCM identity vault", func(t *testing.T) {
		vc, err := compliance_service.LoadVaultCryptoFromEnv(ctx)
		require.NoError(t, err)

		civilEnc, keyVer, err := vc.EncryptJSON(compliance_models.CivilIdentityVaultPayload{
			UserID: 42, FirstName: "Alice", LastName: "Dupont", Email: "alice@numan.test", Phone: "+33600000000",
		})
		require.NoError(t, err)
		accEnc, _, err := vc.EncryptJSON(compliance_models.AccountMetaVaultPayload{
			UserID: 42, Username: "alice", SessionCount: 2,
		})
		require.NoError(t, err)

		var sawAudit bool
		test.SetupMockDB(t,
			func(query string, args []driver.NamedValue) (driver.Rows, error) {
				switch {
				case strings.Contains(query, "compliance.lcen_identity_vault"):
					return test.NewMockRows(
						[]string{"user_id", "email_sha256", "civil_identity_enc", "account_meta_enc", "key_version", "closed_at", "account_expires_at", "civil_expires_at", "created_at"},
						[][]driver.Value{{
							int64(42), vc.HashEmailDeterministic("alice@numan.test"), civilEnc, accEnc,
							int64(keyVer), int64(1700000000000), int64(1800000000000), int64(1900000000000), int64(1700000000000),
						}},
					), nil
				case strings.Contains(query, "compliance.lcen_activity_logs"):
					return test.NewMockRows(
						[]string{"id", "user_id", "session_id", "ip_addr", "source_port", "action_type", "entity_type", "entity_id", "user_agent_hash", "occurred_at"},
						[][]driver.Value{{int64(901), int64(42), int64(10), "198.51.100.7", int64(54321), int64(compliance_models.LCENActionLogin), int64(compliance_models.LCENEntityUser), int64(42), "ua-hash", int64(1700000001000)}},
					), nil
				case strings.Contains(query, "moderation.legal_holds"):
					return test.NewMockRows(
						[]string{"id", "target_type", "target_id", "user_id", "legal_basis_ref", "authority", "created_by", "snapshot_json", "vault_media_paths", "expires_at", "released_at", "created_at"},
						nil,
					), nil
				}
				return test.NewMockRows(nil, nil), nil
			},
			func(query string, args []driver.NamedValue) (driver.Result, error) {
				if strings.Contains(query, "compliance.vault_access_audit") {
					sawAudit = true
				}
				return driver.RowsAffected(1), nil
			},
		)

		out, err := gdpr_service.AdminExportRequisitionService(ctx, 1, gdpr_models.AdminRequisitionExportInput{
			UserID:        42,
			LegalBasisRef: "REQ-TJ-PARIS-2026-99",
		})
		require.NoError(t, err)
		assert.True(t, sawAudit)
		require.NotNil(t, out.CivilIdentity)
		assert.Equal(t, "Alice", out.CivilIdentity.FirstName)
		assert.Equal(t, "alice@numan.test", out.CivilIdentity.Email)
		require.NotNil(t, out.AccountMeta)
		assert.Equal(t, "alice", out.AccountMeta.Username)
		require.Len(t, out.LCENActivityLogs, 1)
		assert.Equal(t, "198.51.100.7", out.LCENActivityLogs[0].IPAddr)
	})

	t.Run("AdminReplayErasuresService detects resurrected users post-backup and requeues them", func(t *testing.T) {
		var requeuedInsertCount int
		test.SetupMockDB(t,
			func(query string, args []driver.NamedValue) (driver.Rows, error) {
				switch {
				case strings.Contains(query, "func_list_completed_erasures_since"):
					return test.NewMockRows(
						[]string{"request_id", "user_id", "email_sha256", "completed_at"},
						[][]driver.Value{
							{int64(1), int64(42), strings.Repeat("d", 64), int64(1700000100000)},
							{int64(2), int64(43), strings.Repeat("e", 64), int64(1700000200000)},
						},
					), nil
				case strings.Contains(query, "SELECT EXISTS(SELECT 1 FROM auth.users"):
					uid, _ := args[0].Value.(int64)
					return test.NewMockRows([]string{"exists"}, [][]driver.Value{{uid == 42}}), nil
				}
				return test.NewMockRows(nil, nil), nil
			},
			func(query string, args []driver.NamedValue) (driver.Result, error) {
				if strings.Contains(query, "INSERT INTO compliance.erasure_requests") {
					requeuedInsertCount++
				}
				return driver.RowsAffected(1), nil
			},
		)

		out, err := gdpr_service.AdminReplayErasuresService(ctx, 1, gdpr_models.AdminReplayErasuresInput{
			SinceMs:       1700000000000,
			LegalBasisRef: "DR-RESTORE-2026-05",
			DryRun:        false,
		})
		require.NoError(t, err)
		assert.Equal(t, 2, out.FoundCompleted)
		assert.Equal(t, 1, out.RequeuedCount)
		assert.Equal(t, 1, out.AlreadyPurgedCount)
		assert.Equal(t, []int64{42}, out.RequeuedUserIDs)
		assert.Equal(t, 1, requeuedInsertCount)
	})
}
