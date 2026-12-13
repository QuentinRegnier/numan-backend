package vision_service_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql/driver"
	"encoding/hex"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/vision_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg/metrics"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/vision_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func makeTestPNG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 12, 12))
	img.Set(1, 1, color.RGBA{R: 120, G: 200, B: 80, A: 255})
	var buf bytes.Buffer
	require.NoError(t, png.Encode(&buf, img))
	return buf.Bytes()
}

type stubPDQExtractor struct {
	fn func(ctx context.Context, item vision_models.PendingPDQBlobItem) (vision_service.PDQExtractionResult, error)
}

func (s *stubPDQExtractor) ExtractPDQ(ctx context.Context, item vision_models.PendingPDQBlobItem) (vision_service.PDQExtractionResult, error) {
	return s.fn(ctx, item)
}

func TestBackfillLegacyMediaSHA256Batch(t *testing.T) {
	_ = test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(1))
	pools := test.SetupTestMinioPools(t)
	t.Setenv("MINIO_BUCKET_NAME", variables.DefaultPrivateBucketName)

	imgBytes := makeTestPNG(t)
	sum := sha256.Sum256(imgBytes)
	expectedSHA := hex.EncodeToString(sum[:])
	expectedBlobPath := "blobs/v1/" + expectedSHA[0:2] + "/" + expectedSHA[2:4] + "/" + expectedSHA + ".png"

	pools.Hot.SeedObject(variables.DefaultPrivateBucketName, "users/7/media/legacy.png", imgBytes)

	resolveCols := []string{
		"id", "sha256", "storage_path", "size_bytes", "format",
		"width", "height", "storage_status", "ref_count",
		"grace_until", "purge_claimed_at", "created_at", "updated_at",
		"was_created", "prev_storage_status",
	}

	linkedCalled := false
	test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
		switch {
		case strings.Contains(query, "content.func_list_legacy_media_without_blob"):
			return test.NewMockRows([]string{"id", "owner_id", "storage_path", "visibility", "created_at"}, [][]driver.Value{
				{int64(301), int64(7), "users/7/media/legacy.png", int64(1), int64(1700000000000)},
			}), nil
		case strings.Contains(query, "content.func_resolve_or_create_media_blob"):
			return test.NewMockRows(resolveCols, [][]driver.Value{
				{int64(8001), expectedSHA, expectedBlobPath, int64(len(imgBytes)), "png", int64(12), int64(12), int64(1), int64(1), int64(0), int64(0), int64(1700000000000), int64(1700000000000), true, int64(0)},
			}), nil
		case strings.Contains(query, "content.func_link_media_to_blob"):
			linkedCalled = true
			return test.NewMockRows([]string{"func_link_media_to_blob"}, [][]driver.Value{{true}}), nil
		}
		return test.NewMockRows(nil, nil), nil
	}, nil)

	stats, err := vision_service.BackfillLegacyMediaSHA256Batch(context.Background(), 0, 50)
	require.NoError(t, err)
	assert.Equal(t, 1, stats.Scanned)
	assert.Equal(t, 1, stats.Linked)
	assert.Equal(t, 0, stats.Failed)
	assert.True(t, stats.Exhausted)
	assert.True(t, linkedCalled)
	assert.True(t, pools.Hot.HasObject(variables.DefaultPrivateBucketName, expectedBlobPath))
}

func TestComputePDQBatch_SuccessQuarantineAndHTTPWorkerHMAC(t *testing.T) {
	ctx := context.Background()
	sha1 := strings.Repeat("aa", 32)
	sha2 := strings.Repeat("bb", 32)
	pdqBytes := bytes.Repeat([]byte{0x7f}, 32)

	var upsertedBlobID int64
	var quarantinedBlobID int64

	test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
		switch {
		case strings.Contains(query, "content.func_list_blobs_pending_pdq"):
			return test.NewMockRows([]string{"blob_id", "sha256", "storage_path", "format", "retry_count", "created_at"}, [][]driver.Value{
				{int64(101), sha1, "blobs/v1/aa/aa/" + sha1 + ".avif", "avif", int64(0), int64(1700000000000)},
				{int64(102), sha2, "blobs/v1/bb/bb/" + sha2 + ".avif", "avif", int64(4), int64(1700000000000)},
			}), nil
		case strings.Contains(query, "content.func_record_media_visual_index_failure"):
			quarantinedBlobID = args[0].Value.(int64)
			return test.NewMockRows([]string{"func_record_media_visual_index_failure"}, [][]driver.Value{{int64(variables.VisualIndexStatusQuarantined)}}), nil
		}
		return test.NewMockRows(nil, nil), nil
	}, func(query string, args []driver.NamedValue) (driver.Result, error) {
		if strings.Contains(query, "content.func_upsert_media_visual_index_pdq") {
			upsertedBlobID = args[0].Value.(int64)
		}
		return driver.RowsAffected(1), nil
	})

	// 1. Stub extractor: blob 101 succeeds, blob 102 fails -> quarantined
	vision_service.SetPDQExtractor(&stubPDQExtractor{
		fn: func(_ context.Context, item vision_models.PendingPDQBlobItem) (vision_service.PDQExtractionResult, error) {
			if item.BlobID == 102 {
				return vision_service.PDQExtractionResult{}, numan_error.New("decode failure")
			}
			return vision_service.PDQExtractionResult{PDQHash: pdqBytes, PDQQuality: 96, AlgoVersion: "pdq-v1"}, nil
		},
	})
	t.Cleanup(func() { vision_service.SetPDQExtractor(nil) })

	stats, err := vision_service.ComputePDQBatch(ctx, 0, 50)
	require.NoError(t, err)
	assert.Equal(t, 2, stats.Scanned)
	assert.Equal(t, 1, stats.Indexed)
	assert.Equal(t, 1, stats.Quarantined)
	assert.Equal(t, int64(101), upsertedBlobID)
	assert.Equal(t, int64(102), quarantinedBlobID)

	// 2. Real HMAC HTTP client against local httptest vision worker
	vision_service.SetPDQExtractor(nil)
	var sawSig, sawTS string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawSig = r.Header.Get("X-Vision-Signature")
		sawTS = r.Header.Get("X-Vision-Timestamp")
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"pdq_hash_hex": hex.EncodeToString(pdqBytes),
			"pdq_quality":  88,
			"algo_version": "pdq-v1",
		})
	}))
	defer srv.Close()

	t.Setenv("VISION_WORKER_URL", srv.URL)
	t.Setenv("VISION_WORKER_SIGNING_KEYS", "v1:super-secret-vision-key")

	ext := vision_service.ResolvePDQExtractor()
	require.NotNil(t, ext)
	res, errHTTP := ext.ExtractPDQ(ctx, vision_models.PendingPDQBlobItem{BlobID: 101, SHA256: sha1, StoragePath: "blobs/v1/aa/aa/" + sha1 + ".avif", Format: "avif"})
	require.NoError(t, errHTTP)
	assert.Equal(t, pdqBytes, res.PDQHash)
	assert.Equal(t, int16(88), res.PDQQuality)
	assert.NotEmpty(t, sawSig)
	assert.NotEmpty(t, sawTS)
}

func TestVerifyBlobIntegrityBatch_AndDebtRefresh(t *testing.T) {
	pools := test.SetupTestMinioPools(t)
	t.Setenv("MINIO_BUCKET_NAME", variables.DefaultPrivateBucketName)

	goodBytes := []byte("valid-avif-blob-bytes")
	goodSum := sha256.Sum256(goodBytes)
	goodSHA := hex.EncodeToString(goodSum[:])
	goodPath := "blobs/v1/" + goodSHA[0:2] + "/" + goodSHA[2:4] + "/" + goodSHA + ".avif"
	badPath := "blobs/v1/ff/ff/" + strings.Repeat("ff", 32) + ".avif"

	pools.Hot.SeedObject(variables.DefaultPrivateBucketName, goodPath, goodBytes)
	pools.Hot.SeedObject(variables.DefaultPrivateBucketName, badPath, []byte("corrupted"))

	test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
		switch {
		case strings.Contains(query, "content.func_list_active_blobs_for_integrity"):
			return test.NewMockRows([]string{"id", "sha256", "storage_path", "size_bytes"}, [][]driver.Value{
				{int64(1), goodSHA, goodPath, int64(len(goodBytes))},
				{int64(2), strings.Repeat("ff", 32), badPath, int64(999)},
			}), nil
		case strings.Contains(query, "content.func_get_vision_indexing_debt"):
			return test.NewMockRows([]string{
				"sha256_backlog_count", "sha256_oldest_age_ms",
				"pdq_backlog_count", "pdq_oldest_age_ms",
				"orb_backlog_count", "orb_oldest_age_ms",
				"quarantined_count", "indexed_pdq_count", "indexed_orb_count",
			}, [][]driver.Value{
				{int64(5), int64(10000), int64(20), int64(20000), int64(30), int64(30000), int64(1), int64(50), int64(0)},
			}), nil
		}
		return test.NewMockRows(nil, nil), nil
	}, nil)

	stats, err := vision_service.VerifyBlobIntegrityBatch(context.Background(), 0, 50)
	require.NoError(t, err)
	assert.Equal(t, 1, stats.Verified)
	assert.Equal(t, 1, stats.Mismatches)
	assert.Equal(t, 0, stats.Errors)

	debt, errDebt := vision_service.RefreshVisionIndexingDebt(context.Background())
	require.NoError(t, errDebt)
	assert.Equal(t, int64(20), debt.PDQ.BacklogCount)
	require.NotNil(t, metrics.Default().VisionIndexingDebtSnapshot())
	assert.Equal(t, int64(20), metrics.Default().VisionIndexingDebtSnapshot().PDQ.BacklogCount)
}

type stubORBExtractor struct {
	fn func(ctx context.Context, item vision_models.PendingORBBlobItem) (vision_service.ORBExtractionResult, error)
}

func (s *stubORBExtractor) ExtractORB(ctx context.Context, item vision_models.PendingORBBlobItem) (vision_service.ORBExtractionResult, error) {
	return s.fn(ctx, item)
}

type stubRebuilder struct {
	chunks int
	final  bool
}

func (s *stubRebuilder) RebuildIndexChunk(_ context.Context, items []vision_models.RebuildVisualIndexItem, finalize bool) (vision_service.VisualIndexRebuildResult, error) {
	s.chunks++
	s.final = finalize
	return vision_service.VisualIndexRebuildResult{
		IndexedBlobs: len(items),
		SkippedBlobs: 0,
		IndexBackend: "faiss",
	}, nil
}

func TestExtractORBBatch_NominalAndQuarantine(t *testing.T) {
	sha1 := strings.Repeat("11", 32)
	sha2 := strings.Repeat("22", 32)
	upserted := 0
	failures := 0

	test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
		switch {
		case strings.Contains(query, "content.func_list_blobs_pending_orb"):
			return test.NewMockRows([]string{"blob_id", "sha256", "storage_path", "format", "retry_count", "created_at"}, [][]driver.Value{
				{int64(101), sha1, "blobs/v1/11/11/" + sha1 + ".avif", "avif", int64(0), int64(1700000000000)},
				{int64(102), sha2, "blobs/v1/22/22/" + sha2 + ".avif", "avif", int64(4), int64(1700000001000)},
			}), nil
		case strings.Contains(query, "content.func_record_media_visual_index_failure"):
			failures++
			return test.NewMockRows([]string{"func_record_media_visual_index_failure"}, [][]driver.Value{
				{int64(variables.VisualIndexStatusQuarantined)},
			}), nil
		}
		return test.NewMockRows(nil, nil), nil
	}, func(query string, args []driver.NamedValue) (driver.Result, error) {
		if strings.Contains(query, "content.func_upsert_media_visual_index_orb") {
			upserted++
		}
		return driver.RowsAffected(1), nil
	})

	vision_service.SetORBExtractor(&stubORBExtractor{
		fn: func(_ context.Context, item vision_models.PendingORBBlobItem) (vision_service.ORBExtractionResult, error) {
			if item.BlobID == 102 {
				return vision_service.ORBExtractionResult{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "decode error", nil)
			}
			return vision_service.ORBExtractionResult{
				KeypointsCount: 910,
				FeaturePath:    "orb/v1/11/11/" + sha1 + ".orb",
				AlgoVersion:    "orb-v1",
			}, nil
		},
	})
	defer vision_service.SetORBExtractor(nil)

	stats, err := vision_service.ExtractORBBatch(context.Background(), 0, 50)
	require.NoError(t, err)
	assert.Equal(t, 2, stats.Scanned)
	assert.Equal(t, 1, stats.Indexed)
	assert.Equal(t, 1, stats.Quarantined)
	assert.Equal(t, 1, upserted)
	assert.Equal(t, 1, failures)
	assert.True(t, stats.Exhausted)
}

func TestRebuildVisualIndexBatch_And_IngestProcessor(t *testing.T) {
	sha := strings.Repeat("aa", 32)
	pdqHex := strings.Repeat("cd", 32)
	pdqUpserts := 0
	orbUpserts := 0
	failRecs := 0

	test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
		switch {
		case strings.Contains(query, "content.func_list_blobs_for_visual_index_rebuild"):
			return test.NewMockRows([]string{"blob_id", "sha256", "storage_path", "orb_feature_path", "orb_keypoints_count"}, [][]driver.Value{
				{int64(201), sha, "blobs/v1/aa/aa/" + sha + ".avif", "orb/v1/aa/aa/" + sha + ".orb", int64(850)},
			}), nil
		case strings.Contains(query, "content.func_record_media_visual_index_failure"):
			failRecs++
			return test.NewMockRows([]string{"func_record_media_visual_index_failure"}, [][]driver.Value{
				{int64(variables.VisualIndexStatusFailed)},
			}), nil
		}
		return test.NewMockRows(nil, nil), nil
	}, func(query string, args []driver.NamedValue) (driver.Result, error) {
		if strings.Contains(query, "content.func_upsert_media_visual_index_pdq") {
			pdqUpserts++
		}
		if strings.Contains(query, "content.func_upsert_media_visual_index_orb") {
			orbUpserts++
		}
		return driver.RowsAffected(1), nil
	})

	reb := &stubRebuilder{}
	vision_service.SetVisualIndexRebuilder(reb)
	defer vision_service.SetVisualIndexRebuilder(nil)

	rStats, err := vision_service.RebuildVisualIndexBatch(context.Background(), 0, 200)
	require.NoError(t, err)
	assert.Equal(t, 1, rStats.IndexedBlobs)
	assert.True(t, rStats.Exhausted)
	assert.True(t, reb.final)

	proc := vision_service.NewIngestProcessor()
	ackOK, errOK := proc.ProcessVisionIngestResult(context.Background(), vision_models.VisionIngestResultInput{
		BlobID:            201,
		SHA256:            sha,
		PDQHashHex:        pdqHex,
		PDQQuality:        92,
		ORBKeypointsCount: 850,
		ORBFeaturePath:    "orb/v1/aa/aa/" + sha + ".orb",
		AlgoVersion:       "pdq-orb-v1",
		Status:            "ok",
	})
	require.NoError(t, errOK)
	assert.Equal(t, variables.VisualIndexStatusIndexed, ackOK.IndexStatus)
	assert.Equal(t, 1, pdqUpserts)
	assert.Equal(t, 1, orbUpserts)

	ackErr, errFail := proc.ProcessVisionIngestResult(context.Background(), vision_models.VisionIngestResultInput{
		BlobID:      202,
		SHA256:      sha,
		AlgoVersion: "orb-v1",
		Status:      "error",
		Error:       "unsupported pixel format",
	})
	require.NoError(t, errFail)
	assert.Equal(t, variables.VisualIndexStatusFailed, ackErr.IndexStatus)
	assert.Equal(t, 1, failRecs)
}
