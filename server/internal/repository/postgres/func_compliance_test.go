package postgres_test

import (
	"context"
	"database/sql/driver"
	"strings"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/compliance_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	repoPostgres "github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestComplianceSQLRepositoryFunctions(t *testing.T) {
	ctx := context.Background()
	var execQueries []string

	test.SetupMockDB(t,
		func(query string, args []driver.NamedValue) (driver.Rows, error) {
			switch {
			case strings.Contains(query, "compliance.func_ensure_lcen_log_partitions"):
				return test.NewMockRows([]string{"created"}, [][]driver.Value{{int64(2)}}), nil
			case strings.Contains(query, "compliance.func_drop_expired_lcen_log_partitions"):
				return test.NewMockRows([]string{"removed"}, [][]driver.Value{{int64(12)}}), nil
			case strings.Contains(query, "compliance.func_purge_expired_vault_audit"):
				return test.NewMockRows([]string{"deleted"}, [][]driver.Value{{int64(5)}}), nil
			case strings.Contains(query, "compliance.func_purge_expired_lcen_vault"):
				return test.NewMockRows([]string{"scrubbed_account_meta", "deleted_civil_rows"}, [][]driver.Value{{int64(3), int64(1)}}), nil
			case strings.Contains(query, "compliance.func_archive_and_purge_moderation"):
				return test.NewMockRows([]string{"archived_count", "purged_archive_count"}, [][]driver.Value{{int64(4), int64(2)}}), nil
			case strings.Contains(query, "moderation.func_purge_expired_stegano_bans"):
				return test.NewMockRows([]string{"user_id", "email_hash", "phone_hash"}, [][]driver.Value{
					{int64(501), "ehash-501", "phash-501"},
					{int64(502), "ehash-502", ""},
				}), nil
			case strings.Contains(query, "moderation.func_expire_legal_holds"):
				return test.NewMockRows([]string{"hold_id", "vault_media_paths"}, [][]driver.Value{{int64(9001), `{"legal-holds/9001/media/10.avif"}`}}), nil
			case strings.Contains(query, "messaging.func_purge_orphan_conversations"):
				return test.NewMockRows([]string{"conversation_id", "media_ids"}, [][]driver.Value{{int64(3001), `{4001,4002}`}}), nil
			case strings.Contains(query, "FROM compliance.lcen_identity_vault"):
				return test.NewMockRows(
					[]string{"user_id", "email_sha256", "civil_identity_enc", "account_meta_enc", "key_version", "closed_at", "account_expires_at", "civil_expires_at", "created_at"},
					[][]driver.Value{{int64(42), "hash42", []byte("cipher-civil"), []byte("cipher-meta"), int64(1), int64(1700000000000), int64(1731536000000), int64(1857680000000), int64(1700000000000)}},
				), nil
			case strings.Contains(query, "FROM compliance.lcen_activity_logs"):
				return test.NewMockRows(
					[]string{"id", "user_id", "session_id", "ip_addr", "source_port", "action_type", "entity_type", "entity_id", "user_agent_hash", "occurred_at"},
					[][]driver.Value{{int64(1), int64(42), int64(99), "198.51.100.1", int64(54321), int64(3), int64(3), int64(888), "uahash", int64(1700000000000)}},
				), nil
			case strings.Contains(query, "compliance.func_list_completed_erasures_since"):
				return test.NewMockRows(
					[]string{"request_id", "user_id", "email_sha256", "completed_at"},
					[][]driver.Value{{int64(7001), int64(42), "hash42", int64(1700000001000)}},
				), nil
			default:
				return test.NewMockRows([]string{"ok"}, nil), nil
			}
		},
		func(query string, args []driver.NamedValue) (driver.Result, error) {
			execQueries = append(execQueries, query)
			return driver.RowsAffected(1), nil
		},
	)

	created, err := repoPostgres.FuncEnsureLCENLogPartitions(ctx, 3)
	require.NoError(t, err)
	assert.Equal(t, 2, created)

	removed, err := repoPostgres.FuncDropExpiredLCENLogPartitions(ctx, 1700000000000, 5000)
	require.NoError(t, err)
	assert.Equal(t, int64(12), removed)

	auditPurged, err := repoPostgres.FuncPurgeExpiredVaultAudit(ctx, 1700000000000, 1000)
	require.NoError(t, err)
	assert.Equal(t, int64(5), auditPurged)

	scrubbed, deleted, err := repoPostgres.FuncPurgeExpiredLCENVault(ctx, 1750000000000, 1000)
	require.NoError(t, err)
	assert.Equal(t, int64(3), scrubbed)
	assert.Equal(t, int64(1), deleted)

	archived, purged, err := repoPostgres.FuncArchiveAndPurgeModeration(ctx, 100, 200, 300, 1000)
	require.NoError(t, err)
	assert.Equal(t, int64(4), archived)
	assert.Equal(t, int64(2), purged)

	expiredBans, err := repoPostgres.FuncPurgeExpiredSteganoBans(ctx, 1750000000000, 1000)
	require.NoError(t, err)
	require.Len(t, expiredBans, 2)
	assert.Equal(t, int64(501), expiredBans[0].UserID)
	assert.Equal(t, "ehash-501", expiredBans[0].EmailHash)
	assert.Equal(t, "phash-501", expiredBans[0].PhoneHash)
	assert.Equal(t, int64(502), expiredBans[1].UserID)

	expiredHolds, err := repoPostgres.FuncExpireLegalHolds(ctx, 1750000000000, 1000)
	require.NoError(t, err)
	require.Len(t, expiredHolds, 1)
	assert.Equal(t, []string{"legal-holds/9001/media/10.avif"}, expiredHolds[0].VaultMediaPaths)

	orphans, err := repoPostgres.FuncPurgeOrphanConversations(ctx, 1750000000000, 500)
	require.NoError(t, err)
	require.Len(t, orphans, 1)
	assert.Equal(t, []int64{4001, 4002}, orphans[0].MediaIDs)

	rec := compliance_models.LCENIdentityVaultRecord{
		UserID:           42,
		EmailSHA256:      "hash42",
		CivilIdentityEnc: []byte("cipher-civil"),
		AccountMetaEnc:   []byte("cipher-meta"),
		KeyVersion:       1,
		ClosedAt:         1700000000000,
		AccountExpiresAt: 1731536000000,
		CivilExpiresAt:   1857680000000,
		CreatedAt:        1700000000000,
	}
	require.NoError(t, repoPostgres.FuncUpsertLCENIdentityVault(ctx, rec))

	got, err := repoPostgres.FuncGetLCENIdentityVault(ctx, 42, "")
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, "hash42", got.EmailSHA256)

	logs, err := repoPostgres.FuncQueryLCENActivityLogs(ctx, 42, 0, 0, 100)
	require.NoError(t, err)
	require.Len(t, logs, 1)
	assert.Equal(t, "198.51.100.1", logs[0].IPAddr)

	erasures, err := repoPostgres.FuncListCompletedErasuresSince(ctx, 1600000000000)
	require.NoError(t, err)
	require.Len(t, erasures, 1)
	assert.Equal(t, int64(42), erasures[0].UserID)

	assert.NotEmpty(t, execQueries)
}
