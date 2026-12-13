package vision_service_test

import (
	"context"
	"database/sql/driver"
	"strings"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/vision_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	repoRedis "github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/vision_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPreserveVisualMatchesInLegalVaultService(t *testing.T) {
	_ = test.SetupTestRedis(t)
	pools := test.SetupTestMinioPools(t)

	sha := strings.Repeat("aa", 32)
	hotPath := "blobs/v1/aa/aa/" + sha + ".avif"
	pools.Hot.SeedObject(variables.DefaultPrivateBucketName, hotPath, []byte("binary-evidence-avif"))

	sess := vision_models.VisualSearchSession{
		SearchID:          99901,
		AdminUserID:       42,
		SourceMediaID:     1001,
		SourceBlobID:      500,
		SourceStoragePath: hotPath,
		SourceSHA256:      sha,
		CurrentLimit:      100,
		Status:            1,
		CreatedAt:         domain.NowMillis(),
		UpdatedAt:         domain.NowMillis(),
		ExpiresAt:         domain.NowMillis() + 3600_000,
	}
	require.NoError(t, repoRedis.SaveVisualSearchSession(context.Background(), sess, time.Hour))

	auditCount := 0
	holdCount := 0

	test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
		switch {
		case strings.Contains(query, "content.get_media"):
			return test.NewMockRows([]string{
				"id", "owner_id", "blob_id", "storage_path", "visibility", "created_at", "updated_at",
			}, [][]driver.Value{
				{int64(1001), int64(77), int64(500), hotPath, int64(2), int64(1700000000000), int64(1700000000000)},
			}), nil
		case strings.Contains(query, "content.func_get_media_blob_by_id"):
			return test.NewMockRows([]string{
				"id", "sha256", "storage_path", "size_bytes", "format", "width", "height",
				"storage_status", "ref_count", "grace_until", "purge_claimed_at", "created_at", "updated_at",
			}, [][]driver.Value{
				{int64(500), sha, hotPath, int64(20), "avif", int64(64), int64(64), int64(1), int64(1), int64(0), int64(0), int64(1700000000000), int64(1700000000000)},
			}), nil
		case strings.Contains(query, "compliance.lcen_activity_logs"):
			return test.NewMockRows([]string{
				"id", "user_id", "session_id", "ip_addr", "source_port", "action_type", "entity_type", "entity_id", "user_agent_hash", "occurred_at",
			}, [][]driver.Value{
				{int64(1), int64(77), int64(999), "203.0.113.10", int64(443), int64(1), int64(1), int64(1001), "ua-hash", int64(1700000000000)},
			}), nil
		}
		return test.NewMockRows(nil, nil), nil
	}, func(query string, args []driver.NamedValue) (driver.Result, error) {
		if strings.Contains(query, "vault_access_audit") {
			auditCount++
		}
		if strings.Contains(query, "legal_holds") {
			holdCount++
		}
		return driver.RowsAffected(1), nil
	})

	out, err := vision_service.PreserveVisualMatchesInLegalVaultService(
		context.Background(),
		42,
		99901,
		vision_models.PreserveVisualMatchesInput{
			MediaIDs:        []int64{1001},
			Reason:          "Requisition judiciaire PHAROS - scelle de preuve",
			CaseRef:         "REQ-2026-PHAROS-42",
			IncludeLCENLogs: true,
		},
	)
	require.NoError(t, err)
	assert.Equal(t, 1, auditCount)
	assert.Equal(t, 1, holdCount)
	assert.Equal(t, "REQ-2026-PHAROS-42", out.CaseRef)
	require.Len(t, out.Items, 1)
	assert.Equal(t, sha, out.Items[0].SHA256)
	assert.Equal(t, 1, out.Items[0].LCENLogsCount)
	require.Len(t, out.VaultMediaPaths, 1)
	assert.True(t, pools.LegalVault.HasObject("numan-legal-vault", out.VaultMediaPaths[0]))
	assert.NotEmpty(t, out.EvidentiaryNote)
}
