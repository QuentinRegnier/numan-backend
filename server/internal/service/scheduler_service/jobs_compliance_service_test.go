package scheduler_service

import (
	"context"
	"database/sql/driver"
	"strings"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/scheduler_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/minio"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	repoRedis "github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRunComplianceLCENPartitionsMaintenance_ImmediateWhenZeroRetention(t *testing.T) {
	ctx := context.Background()
	origRet := variables.LCENActivityLogRetention
	variables.LCENActivityLogRetention = 0
	t.Cleanup(func() { variables.LCENActivityLogRetention = origRet })

	var dropCutoff int64
	test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
		switch {
		case strings.Contains(query, "compliance.func_ensure_lcen_log_partitions"):
			return test.NewMockRows([]string{"created"}, [][]driver.Value{{int64(3)}}), nil
		case strings.Contains(query, "compliance.func_drop_expired_lcen_log_partitions"):
			if len(args) > 0 {
				if v, ok := args[0].Value.(int64); ok {
					dropCutoff = v
				}
			}
			return test.NewMockRows([]string{"removed"}, [][]driver.Value{{int64(4)}}), nil
		default:
			return test.NewMockRows([]string{"ok"}, nil), nil
		}
	}, nil)

	cp, done, err := runComplianceLCENPartitionsMaintenance(ctx, scheduler_models.JobCheckpoint{}, false)
	require.NoError(t, err)
	assert.True(t, done)
	assert.Equal(t, int64(7), cp.ItemsDone)
	assert.Greater(t, dropCutoff, int64(0), "cutoff must be >= now when retention is 0s")
}

func TestRunComplianceVaultExpirationPurge_SRemSteganoAndRemoveLegalVaultBatch(t *testing.T) {
	ctx := context.Background()
	test.SetupTestRedis(t)
	pools := test.SetupTestMinioPools(t)

	// Seed SteganoBanlist with an expired user (501) and an active user (502)
	require.NoError(t, repoRedis.SteganoBanlist.SAdd(ctx, "global", "501", "502"))

	// Seed MinIO Legal Vault with an expired hold file and an active hold file
	vaultBucket := minio.LegalVaultBucketName()
	pools.LegalVault.SeedObject(vaultBucket, "legal-holds/9001/media/10.avif", []byte("frozen-evidence"))
	pools.LegalVault.SeedObject(vaultBucket, "legal-holds/9002/media/20.avif", []byte("still-active"))

	test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
		switch {
		case strings.Contains(query, "compliance.func_purge_expired_lcen_vault"):
			return test.NewMockRows([]string{"scrubbed_account_meta", "deleted_civil_rows"}, [][]driver.Value{{int64(2), int64(1)}}), nil
		case strings.Contains(query, "compliance.func_archive_and_purge_moderation"):
			return test.NewMockRows([]string{"archived_count", "purged_archive_count"}, [][]driver.Value{{int64(3), int64(1)}}), nil
		case strings.Contains(query, "compliance.func_purge_expired_vault_audit"):
			return test.NewMockRows([]string{"deleted"}, [][]driver.Value{{int64(4)}}), nil
		case strings.Contains(query, "moderation.func_purge_expired_stegano_bans"):
			return test.NewMockRows([]string{"user_id", "email_hash", "phone_hash"}, [][]driver.Value{{int64(501), "expired-email-hash", "expired-phone-hash"}}), nil
		case strings.Contains(query, "moderation.func_expire_legal_holds"):
			return test.NewMockRows([]string{"hold_id", "vault_media_paths"}, [][]driver.Value{{int64(9001), `{"legal-holds/9001/media/10.avif"}`}}), nil
		default:
			return test.NewMockRows([]string{"ok"}, nil), nil
		}
	}, nil)

	cp, done, err := runComplianceVaultExpirationPurge(ctx, scheduler_models.JobCheckpoint{}, false)
	require.NoError(t, err)
	assert.True(t, done)
	assert.GreaterOrEqual(t, cp.ItemsDone, int64(13))

	// Verify expired stegano user removed from Redis SteganoBanlist while active user stays
	is501, err := repoRedis.SteganoBanlist.SIsMember(ctx, "global", "501")
	require.NoError(t, err)
	assert.False(t, is501, "expired stegano ban must be removed from Redis L1 SteganoBanlist")

	is502, err := repoRedis.SteganoBanlist.SIsMember(ctx, "global", "502")
	require.NoError(t, err)
	assert.True(t, is502, "active stegano ban must remain in Redis L1 SteganoBanlist")

	// Verify expired legal hold binary media removed from minio-legal-vault via RemoveObjects with ZERO ListObjects
	assert.False(t, pools.LegalVault.HasObject(vaultBucket, "legal-holds/9001/media/10.avif"))
	assert.True(t, pools.LegalVault.HasObject(vaultBucket, "legal-holds/9002/media/20.avif"))
	assert.Equal(t, int64(0), pools.LegalVault.ListCalls.Load(), "STRICT COST RULE: ZERO ListObjects calls permitted on minio-legal-vault")
}

func TestRunComplianceOrphanConversationsPurge_ClearsL1Caches(t *testing.T) {
	ctx := context.Background()
	test.SetupTestRedis(t)

	// Seed L1 caches for orphan conversation 3001 and its media 4001
	require.NoError(t, repoRedis.Conversations.SetPrimitive(ctx, "3001", "conv-data"))
	require.NoError(t, repoRedis.Media.SetPrimitive(ctx, "4001", "media-data"))

	test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
		if strings.Contains(query, "messaging.func_purge_orphan_conversations") {
			return test.NewMockRows([]string{"conversation_id", "media_ids"}, [][]driver.Value{{int64(3001), `{4001}`}}), nil
		}
		return test.NewMockRows([]string{"ok"}, nil), nil
	}, nil)

	cp, done, err := runComplianceOrphanConversationsPurge(ctx, scheduler_models.JobCheckpoint{}, false)
	require.NoError(t, err)
	assert.True(t, done)
	assert.Equal(t, int64(1), cp.ItemsDone)

	_, errConv := repoRedis.Conversations.GetBytes(ctx, "3001")
	assert.Error(t, errConv, "orphan conversation must be evicted from L1")
	_, errMed := repoRedis.Media.GetBytes(ctx, "4001")
	assert.Error(t, errMed, "orphan conversation media must be evicted from L1")
}

func TestRunGDPRAccountErasureSaga_ProcessesDueRequests(t *testing.T) {
	ctx := context.Background()
	test.SetupTestRedis(t)
	_ = test.SetupTestMinioPools(t)

	cols := []string{
		"id", "user_id", "email_sha256", "request_type", "state", "grace_until_ms", "requested_by",
		"reason", "progress_json", "report_json", "last_error", "created_at", "updated_at", "completed_at",
	}
	test.SetupMockDB(t,
		func(query string, args []driver.NamedValue) (driver.Rows, error) {
			if strings.Contains(query, "FROM compliance.erasure_requests") {
				return test.NewMockRows(cols, [][]driver.Value{{
					int64(8001), int64(99), strings.Repeat("a", 64), int64(0), "PURGING_L1", int64(1000), int64(99),
					"", []byte(`{"username":"ghost"}`), []byte(`{}`), "", int64(500), int64(500), int64(0),
				}}), nil
			}
			return test.NewMockRows([]string{"ok"}, nil), nil
		},
		func(query string, args []driver.NamedValue) (driver.Result, error) {
			return driver.RowsAffected(1), nil
		},
	)

	cp, done, err := runGDPRAccountErasureSaga(ctx, scheduler_models.JobCheckpoint{}, false)
	require.NoError(t, err)
	assert.True(t, done)
	assert.Equal(t, int64(1), cp.ItemsDone)
}
