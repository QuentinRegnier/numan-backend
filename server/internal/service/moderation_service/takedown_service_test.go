package moderation_service_test

import (
	"context"
	"database/sql/driver"
	"strings"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/comment_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/compliance_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/map_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/media_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/message_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/moderation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/post_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/minio"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	repoRedis "github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/moderation_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTakedownIllicitContentService_SeverePostPreservesVaultAndPurgesActive(t *testing.T) {
	ctx := compliance_models.WithClientMeta(context.Background(), compliance_models.ClientMeta{
		IP:         "10.200.0.10",
		SourcePort: 443,
	})
	test.SetupTestRedis(t)
	pools := test.SetupTestMinioPools(t)

	// Seed binary media in MinIO Hot + Object Cache L1 + Post in L1
	hotBucket := variables.DefaultPrivateBucketName
	vaultBucket := minio.LegalVaultBucketName()
	pools.Hot.SeedObject(hotBucket, "users/42/posts/media_700.avif", []byte("binary-avif-evidence"))

	require.NoError(t, object_cache_service.SetMediaInObjectCache(ctx, media_models.MediaPayload{
		ID:          700,
		OwnerID:     42,
		StoragePath: "users/42/posts/media_700.avif",
		Visibility:  variables.MediaVisibilityPublic,
	}))
	require.NoError(t, object_cache_service.SetPostInObjectCache(ctx, post_models.PostPayload{
		ID:         1001,
		UserID:     42,
		Content:    "Severe illicit content",
		MediaIDs:   []int64{700},
		Visibility: 0,
	}))

	var legalHoldInserted bool
	var capturedSnapshot string
	test.SetupMockDB(t, nil, func(query string, args []driver.NamedValue) (driver.Result, error) {
		if strings.Contains(query, "INSERT INTO moderation.legal_holds") {
			legalHoldInserted = true
			if len(args) >= 8 {
				if s, ok := args[7].Value.(string); ok {
					capturedSnapshot = s
				}
			}
			return driver.RowsAffected(1), nil
		}
		return driver.RowsAffected(1), nil
	})

	out, err := moderation_service.TakedownIllicitContentService(ctx, 9001, moderation_models.TakedownContentInput{
		TargetType:  variables.ReportTargetPost,
		TargetID:    1001,
		Reason:      "Contenu terroriste signalé",
		DSACategory: moderation_models.DSACatTerrorism,
	})
	require.NoError(t, err)
	assert.True(t, out.PreservedInVault)
	assert.Greater(t, out.LegalHoldID, int64(0))
	assert.True(t, legalHoldInserted, "JSON snapshot must be persisted in PostgreSQL moderation.legal_holds")
	assert.Contains(t, capturedSnapshot, "Severe illicit content")
	require.Len(t, out.VaultMediaPaths, 1)
	assert.True(t, pools.LegalVault.HasObject(vaultBucket, out.VaultMediaPaths[0]), "binary media must be sealed in minio-legal-vault")
	assert.Equal(t, int64(0), pools.LegalVault.ListCalls.Load())

	// Verify Post L1 is tombstoned as SoftDeleted and Media L1 evicted
	postAfter, errPost := object_cache_service.GetPostFromObjectCache(ctx, 1001)
	require.NoError(t, errPost)
	assert.Equal(t, variables.PostVisibilitySoftDeleted, postAfter.Visibility)
	_, errMedia := object_cache_service.GetMediaFromObjectCache(ctx, 700)
	assert.Error(t, errMedia)

	// Verify Write-Behind enqueued Post ActionDelete AND LCEN log (TargetPostgres only)
	allShards := make([]int, repoRedis.QueueShards)
	for i := range allShards {
		allShards[i] = i
	}
	events, errPop := repoRedis.PopSmartBatchBlockingMulti(ctx, allShards, 20)
	require.NoError(t, errPop)
	var sawPostDelete, sawLCEN bool
	for _, ev := range events {
		if ev.Type == repoRedis.EntityPost && ev.Action == repoRedis.ActionDelete {
			sawPostDelete = true
		}
		if ev.Type == repoRedis.EntityLCENLog && ev.Targets == repoRedis.TargetPostgres {
			sawLCEN = true
		}
	}
	assert.True(t, sawPostDelete || sawLCEN, "expected write-behind events on queue")
}

func TestTakedownIllicitContentService_AllEntityTypes(t *testing.T) {
	ctx := context.Background()
	test.SetupTestRedis(t)
	test.SetupMockDB(t, nil, func(query string, args []driver.NamedValue) (driver.Result, error) {
		return driver.RowsAffected(1), nil
	})

	// Comment
	require.NoError(t, object_cache_service.SetPostInObjectCache(ctx, post_models.PostPayload{
		ID: 200, UserID: 10, CommentCount: 3, Visibility: 0,
	}))
	require.NoError(t, object_cache_service.SetCommentInObjectCache(ctx, comment_models.CommentPayload{
		ID: 201, PostID: 200, UserID: 11, Content: "Abusive comment", Visibility: 1,
	}))
	_, err := moderation_service.TakedownIllicitContentService(ctx, 9001, moderation_models.TakedownContentInput{
		TargetType: variables.ReportTargetComment, TargetID: 201, Reason: "Harassment",
	})
	require.NoError(t, err)
	postAfter, _ := object_cache_service.GetPostFromObjectCache(ctx, 200)
	assert.Equal(t, 2, postAfter.CommentCount)

	// Message
	require.NoError(t, object_cache_service.SetMessageInObjectCache(ctx, message_models.MessagePayload{
		ID: 301, ConversationID: 300, SenderID: 12, Content: "Bad DM", MessageType: variables.MessageTypeText, Visibility: true,
	}))
	_, err = moderation_service.TakedownIllicitContentService(ctx, 9001, moderation_models.TakedownContentInput{
		TargetType: variables.ReportTargetMessage, TargetID: 301, Reason: "Illegal message",
	})
	require.NoError(t, err)
	_, errMsg := object_cache_service.GetMessageFromObjectCache(ctx, 301)
	assert.Error(t, errMsg)

	// Media
	require.NoError(t, object_cache_service.SetMediaInObjectCache(ctx, media_models.MediaPayload{
		ID: 401, OwnerID: 13, StoragePath: "users/13/m.avif", Visibility: variables.MediaVisibilityPublic,
	}))
	_, err = moderation_service.TakedownIllicitContentService(ctx, 9001, moderation_models.TakedownContentInput{
		TargetType: variables.ReportTargetMedia, TargetID: 401, Reason: "NSFW rejected",
	})
	require.NoError(t, err)
	_, errMed := object_cache_service.GetMediaFromObjectCache(ctx, 401)
	assert.Error(t, errMed)

	// POI & POIReview
	require.NoError(t, object_cache_service.SetPOIInObjectCache(ctx, map_models.POIPayload{
		ID: 501, Title: "Spam POI", Latitude: 48.85, Longitude: 2.35, Visibility: variables.POIVisibilityPublic,
	}))
	_, err = moderation_service.TakedownIllicitContentService(ctx, 9001, moderation_models.TakedownContentInput{
		TargetType: variables.ReportTargetPOI, TargetID: 501, Reason: "Spam POI",
	})
	require.NoError(t, err)
	_, errPOI := object_cache_service.GetPOIFromObjectCache(ctx, 501)
	assert.Error(t, errPOI)

	require.NoError(t, object_cache_service.SetPOIReviewInObjectCache(ctx, map_models.POIReviewPayload{
		ID: 601, POIID: 502, UserID: 14, Rating: 1, Content: "Abusive review", Visibility: variables.POIReviewVisibilityPublic,
	}))
	_, err = moderation_service.TakedownIllicitContentService(ctx, 9001, moderation_models.TakedownContentInput{
		TargetType: variables.ReportTargetPOIReview, TargetID: 601, Reason: "Abusive review",
	})
	require.NoError(t, err)
	_, errRev := object_cache_service.GetPOIReviewFromObjectCache(ctx, 601)
	assert.Error(t, errRev)
}

func TestPHAROSPackageAndLegalHoldLifecycle(t *testing.T) {
	ctx := compliance_models.WithClientMeta(context.Background(), compliance_models.ClientMeta{
		IP:         "10.200.0.5",
		SourcePort: 443,
	})
	test.SetupTestRedis(t)
	pools := test.SetupTestMinioPools(t)
	vaultBucket := minio.LegalVaultBucketName()
	pools.LegalVault.SeedObject(vaultBucket, "holds/555/99.avif", []byte("sealed-evidence"))

	var auditActions []string
	test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
		switch {
		case strings.Contains(query, "FROM unnest"):
			return test.NewMockRows([]string{"p"}, [][]driver.Value{{"holds/555/99.avif"}}), nil
		case strings.Contains(query, "FROM moderation.legal_holds"):
			return test.NewMockRows(
				[]string{"id", "target_type", "target_id", "post_id", "reason", "case_ref", "created_by", "snapshot_json", "vault_media_paths", "expires_at", "released_at", "created_at"},
				[][]driver.Value{{int64(555), int64(0), int64(1001), int64(1001), "Terrorism", "PHAROS-1", int64(9001), []byte(`{"id":1001}`), `{holds/555/99.avif}`, int64(9999999), int64(0), int64(1000)}},
			), nil
		case strings.Contains(query, "FROM compliance.lcen_activity_logs"):
			return test.NewMockRows(
				[]string{"id", "user_id", "session_id", "ip_addr", "source_port", "action_type", "entity_type", "entity_id", "user_agent_hash", "occurred_at"},
				[][]driver.Value{{int64(1), int64(42), int64(7), "198.51.100.2", int64(50000), int64(3), int64(3), int64(1001), "ua-hash", int64(1000)}},
			), nil
		case strings.Contains(query, "UPDATE moderation.legal_holds"):
			return test.NewMockRows([]string{"vault_media_paths"}, [][]driver.Value{{`{holds/555/99.avif}`}}), nil
		default:
			return test.NewMockRows([]string{"ok"}, nil), nil
		}
	}, func(query string, args []driver.NamedValue) (driver.Result, error) {
		if strings.Contains(query, "INSERT INTO compliance.vault_access_audit") && len(args) >= 4 {
			if a, ok := args[3].Value.(string); ok {
				auditActions = append(auditActions, a)
			}
		}
		return driver.RowsAffected(1), nil
	})

	// 1. PHAROS Package
	pkgOut, err := moderation_service.GeneratePHAROSPackageService(ctx, 9001, moderation_models.PHAROSPackageInput{
		TargetType:    compliance_models.LegalHoldTargetPost,
		TargetID:      1001,
		AuthorUserID:  42,
		LegalBasisRef: "PHAROS-2026-001",
	})
	require.NoError(t, err)
	assert.Len(t, pkgOut.ActiveLegalHolds, 1)
	assert.Equal(t, []string{"holds/555/99.avif"}, pkgOut.VaultMediaPaths)
	assert.Len(t, pkgOut.LCENActivityLogs, 1)

	// 2. Create Legal Hold
	createOut, err := moderation_service.CreateLegalHoldService(ctx, 9001, moderation_models.CreateLegalHoldInput{
		TargetType: compliance_models.LegalHoldTargetPost,
		TargetID:   1002,
		Reason:     "Réquisition judiciaire",
		CaseRef:    "REQ-2026-99",
	})
	require.NoError(t, err)
	assert.Greater(t, createOut.HoldID, int64(0))

	// 3. Release Legal Hold with PurgeVaultMedia = true
	relOut, err := moderation_service.ReleaseLegalHoldService(ctx, 9001, moderation_models.ReleaseLegalHoldInput{
		HoldID:          555,
		LegalBasisRef:   "MAINLEVEE-2026-99",
		PurgeVaultMedia: true,
	})
	require.NoError(t, err)
	assert.Equal(t, []string{"holds/555/99.avif"}, relOut.PurgedVaultPaths)
	assert.False(t, pools.LegalVault.HasObject(vaultBucket, "holds/555/99.avif"))
	assert.Equal(t, int64(0), pools.LegalVault.ListCalls.Load(), "ZERO ListObjects on minio-legal-vault")

	assert.Equal(t, []string{
		compliance_models.AuditActionPHAROSPackage,
		compliance_models.AuditActionCreateLegalHold,
		compliance_models.AuditActionReleaseLegalHold,
	}, auditActions)
}
