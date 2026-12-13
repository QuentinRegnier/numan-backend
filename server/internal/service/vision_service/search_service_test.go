package vision_service_test

import (
	"bytes"
	"context"
	"database/sql/driver"
	"strings"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/vision_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/vision_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type stubSearchClient struct {
	orbHits    []vision_service.ORBCandidateHit
	ransacHits []vision_service.RANSACVerificationResult
}

func (s *stubSearchClient) SearchORBCandidates(_ context.Context, _ int64, _, _, _ string, _, _ int) ([]vision_service.ORBCandidateHit, error) {
	return s.orbHits, nil
}

func (s *stubSearchClient) VerifyRANSAC(_ context.Context, _ string, _ []vision_service.RANSACCandidateRef, _, _ float64) ([]vision_service.RANSACVerificationResult, error) {
	return s.ransacHits, nil
}

func TestPDQHammingAndConfidenceClassification(t *testing.T) {
	a := bytes.Repeat([]byte{0x00}, 32)
	b := bytes.Repeat([]byte{0x00}, 32)
	b[0] = 0xFF // 8 bits flipped
	assert.Equal(t, 8, vision_service.PDQHammingDistance(a, b))
	assert.Equal(t, -1, vision_service.PDQHammingDistance([]byte{1}, b))

	tier1, types1 := vision_service.ClassifyMatchConfidence(vision_models.VisualMatchEvidence{
		ExactSHA256Match:   true,
		PDQHammingDistance: 0,
	})
	assert.Equal(t, vision_models.ConfidenceStrongMatch, tier1)
	assert.Contains(t, types1, vision_models.MatchFilterExact)

	tier2, types2 := vision_service.ClassifyMatchConfidence(vision_models.VisualMatchEvidence{
		PDQHammingDistance: -1,
		ORBMatchedPoints:   20,
		RANSACInliers:      15,
		HomographyValid:    true,
	})
	assert.Equal(t, vision_models.ConfidenceProbableMatch, tier2)
	assert.Contains(t, types2, vision_models.MatchFilterGeometricStrong)

	tier3, _ := vision_service.ClassifyMatchConfidence(vision_models.VisualMatchEvidence{
		PDQHammingDistance: 72,
		ORBMatchedPoints:   8,
	})
	assert.Equal(t, vision_models.ConfidenceReviewRequired, tier3)
}

func TestVisualSearch_StartExpandAndBulkModerate(t *testing.T) {
	_ = test.SetupTestRedis(t)
	_ = test.SetupTestMinioPools(t)

	srcSHA := strings.Repeat("11", 32)
	candSHA := strings.Repeat("22", 32)
	srcPDQ := bytes.Repeat([]byte{0xAA}, 32)
	closePDQ := bytes.Repeat([]byte{0xAA}, 32)
	closePDQ[0] = 0xAB // 1 bit flipped -> Hamming 1

	auditCalls := 0
	sessionCreated := 0

	test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
		switch {
		case strings.Contains(query, "content.func_get_media_blob_by_id"):
			return test.NewMockRows([]string{
				"id", "sha256", "storage_path", "size_bytes", "format", "width", "height",
				"storage_status", "ref_count", "grace_until", "purge_claimed_at", "created_at", "updated_at",
			}, [][]driver.Value{
				{int64(500), srcSHA, "blobs/v1/11/11/" + srcSHA + ".avif", int64(4096), "avif", int64(800), int64(600), int64(1), int64(2), int64(0), int64(0), int64(1700000000000), int64(1700000000000)},
			}), nil
		case strings.Contains(query, "content.func_get_media_visual_index_by_blob"):
			return test.NewMockRows([]string{
				"blob_id", "sha256", "pdq_hash", "pdq_quality", "algo_version",
				"index_status", "orb_keypoints_count", "orb_feature_path",
				"retry_count", "last_error", "indexed_at", "updated_at",
			}, [][]driver.Value{
				{int64(500), srcSHA, srcPDQ, int64(95), "pdq-orb-v1", int64(1), int64(800), "orb/v1/11/11/" + srcSHA + ".orb", int64(0), "", int64(1700000000000), int64(1700000000000)},
			}), nil
		case strings.Contains(query, "content.func_list_visual_index_pdq_candidates"):
			return test.NewMockRows([]string{
				"blob_id", "sha256", "pdq_hash", "pdq_quality", "orb_feature_path", "orb_keypoints_count",
			}, [][]driver.Value{
				{int64(500), srcSHA, srcPDQ, int64(95), "orb/v1/11/11/" + srcSHA + ".orb", int64(800)},
				{int64(501), candSHA, closePDQ, int64(90), "orb/v1/22/22/" + candSHA + ".orb", int64(700)},
			}), nil
		case strings.Contains(query, "content.func_find_media_occurrences_by_blob_ids"):
			return test.NewMockRows([]string{
				"media_id", "blob_id", "owner_id", "storage_path", "visibility", "created_at", "post_ids", "conversation_ids",
			}, [][]driver.Value{
				// Includes soft-deleted (-1) and quarantined (2) occurrences
				{int64(1001), int64(500), int64(10), "blobs/v1/11/11/" + srcSHA + ".avif", int64(variables.MediaVisibilityPublic), int64(1700000001000), "{9001}", "{}"},
				{int64(1002), int64(501), int64(11), "blobs/v1/22/22/" + candSHA + ".avif", int64(variables.MediaVisibilitySoftDeleted), int64(1700000002000), "{}", "{8001}"},
				{int64(1003), int64(502), int64(12), "blobs/v1/33/33/x.avif", int64(variables.MediaVisibilityQuarantine), int64(1700000003000), "{9002}", "{}"},
			}), nil
		case strings.Contains(query, "moderation.func_bulk_update_media_visibility"):
			return test.NewMockRows([]string{"media_id", "old_visibility", "new_visibility"}, [][]driver.Value{
				{int64(1001), int64(1), int64(variables.MediaVisibilityQuarantine)},
				{int64(1002), int64(-1), int64(variables.MediaVisibilityQuarantine)},
			}), nil
		}
		return test.NewMockRows(nil, nil), nil
	}, func(query string, args []driver.NamedValue) (driver.Result, error) {
		if strings.Contains(query, "moderation.func_create_visual_search_session") {
			sessionCreated++
		}
		if strings.Contains(query, "vault_access_audit") {
			auditCalls++
		}
		return driver.RowsAffected(1), nil
	})

	vision_service.SetVisualSearchClient(&stubSearchClient{
		orbHits: []vision_service.ORBCandidateHit{
			{BlobID: 501, MatchedDescriptors: 65, BestHamming: 12, MeanHamming: 24.5},
			{BlobID: 502, MatchedDescriptors: 14, BestHamming: 28, MeanHamming: 40.0},
		},
		ransacHits: []vision_service.RANSACVerificationResult{
			{BlobID: 501, GoodMatches: 50, Inliers: 38, InlierRatio: 0.76, HomographyScore: 0.85, HomographyValid: true},
		},
	})
	defer vision_service.SetVisualSearchClient(nil)

	// 1. Start visual search
	startOut, err := vision_service.StartVisualSearchService(context.Background(), 99, vision_models.StartVisualSearchInput{
		BlobID:    500,
		Limit:     100,
		RunRANSAC: true,
	})
	require.NoError(t, err)
	assert.Equal(t, 1, sessionCreated)
	assert.Equal(t, 1, auditCalls)
	assert.Equal(t, 3, startOut.TotalMatches)
	assert.Equal(t, 2, startOut.StrongCount) // exact 500 + PDQ/RANSAC 501
	assert.Equal(t, 1, startOut.ReviewCount) // partial ORB 502

	// 2. Expand from L1 Redis session with filter=exact (no recomputation)
	expandOut, errExp := vision_service.ExpandVisualSearchService(context.Background(), 99, startOut.SearchID, vision_models.ExpandVisualSearchInput{
		Limit:   500,
		Filters: []string{vision_models.MatchFilterExact},
	})
	require.NoError(t, errExp)
	assert.Equal(t, 1, expandOut.TotalMatches)
	assert.Equal(t, int64(1001), expandOut.Results[0].MediaID)

	// 3. Bulk moderate selected matches (quarantine) -> mandatory audit entry
	modOut, errMod := vision_service.BulkModerateVisualMatchesService(context.Background(), 99, startOut.SearchID, vision_models.BulkModerateVisualMatchesInput{
		MediaIDs:      []int64{1001, 1002},
		Action:        vision_models.BulkModerationActionQuarantine,
		Reason:        "Verification humaine confirmee - contenu illicite",
		LegalBasisRef: "PHAROS-2026-001",
	})
	require.NoError(t, errMod)
	assert.Equal(t, 2, modOut.Updated)
	assert.Equal(t, 2, auditCalls) // 1 for search + 1 for bulk moderate
}
