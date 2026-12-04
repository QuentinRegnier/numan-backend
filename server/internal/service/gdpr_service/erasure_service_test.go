package gdpr_service_test

import (
	"context"
	"database/sql/driver"
	"strings"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/compliance_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/gdpr_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/compliance_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/gdpr_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func mockUserRows(userID int64, username, email, pwHash string) driver.Rows {
	now := time.Now().UTC()
	cols := []string{
		"id", "username", "email", "email_verified", "phone", "phone_verified",
		"password_hash", "first_name", "last_name", "birthdate", "sex", "bio",
		"profile_picture_id", "grade", "location", "school", "work", "badges",
		"desactivated", "banned", "ban_reason", "ban_expires_at", "created_at", "updated_at",
		"two_factor_enabled", "two_factor_method", "totp_secret",
		"trust_score", "last_infraction_at",
	}
	return test.NewMockRows(cols, [][]driver.Value{{
		userID, username, email, true, "+33600000000", true,
		pwHash, "Alice", "Dupont", "1995-01-01T00:00:00Z", int64(1), "bio",
		nil, int64(0), "Paris", "", "", []byte("{}"),
		false, false, nil, nil, now, now,
		false, int64(0), nil,
		float64(0.9), int64(0),
	}})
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
