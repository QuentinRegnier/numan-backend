package admin_handlers_benchmark_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/admin_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/vision_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	repoRedis "github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func BenchmarkStartVisualSearchHandler(b *testing.B) {
	gin.SetMode(gin.TestMode)
	env := test.SetupRealBenchEnvTB(b)
	ctx := context.Background()
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	env.SeedRealDataset(b, ctx, ds)
	_ = setupMinioPoolsForBench(b)
	require.NoError(b, pkg.InitSnowflake(1))

	srcSHA := strings.Repeat("11", 32)
	_, err := env.Postgres.ExecContext(ctx, `
		INSERT INTO content.media_blobs (id, sha256, storage_path, size_bytes, format, width, height, storage_status, ref_count, created_at, updated_at)
		VALUES ($1, $2, $3, 1024, 'avif', 64, 64, 1, 1, $4, $4)
		ON CONFLICT (id) DO NOTHING
	`, int64(500), srcSHA, "blobs/v1/11/11/"+srcSHA+".avif", ds.NowMs)
	require.NoError(b, err)

	_, err = env.Postgres.ExecContext(ctx, `
		INSERT INTO content.media_visual_index (blob_id, sha256, pdq_hash, index_status, indexed_at, updated_at)
		VALUES ($1, $2, $3, 1, $4, $4)
		ON CONFLICT (blob_id) DO NOTHING
	`, int64(500), srcSHA, bytes.Repeat([]byte{0xAA}, 32), ds.NowMs)
	require.NoError(b, err)

	_, err = env.Postgres.ExecContext(ctx, `
		INSERT INTO content.media (id, owner_id, blob_id, storage_path, visibility, created_at, updated_at)
		VALUES ($1, $2, $3, $4, 0, $5, $5)
		ON CONFLICT (id) DO UPDATE SET blob_id = $3
	`, int64(1001), ds.PrimaryUserID, int64(500), "blobs/v1/11/11/"+srcSHA+".avif", ds.NowMs)
	require.NoError(b, err)

	r := gin.New()
	r.POST("/admin/media/visual-search", func(c *gin.Context) {
		c.Set("userID", ds.PrimaryUserID)
		admin_handlers.StartVisualSearchHandler(c)
	})

	payload, err := json.Marshal(vision_models.StartVisualSearchInput{
		BlobID: 500,
		Limit:  100,
	})
	require.NoError(b, err)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		doBenchJSONRequest(b, r, http.MethodPost, "/admin/media/visual-search", payload)
	}
}

func BenchmarkExpandVisualSearchHandler(b *testing.B) {
	gin.SetMode(gin.TestMode)
	env := test.SetupRealBenchEnvTB(b)
	ctx := context.Background()
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	env.SeedRealDataset(b, ctx, ds)
	_ = setupMinioPoolsForBench(b)

	srcSHA := strings.Repeat("11", 32)
	srcPDQ := bytes.Repeat([]byte{0xAA}, 32)

	sess := vision_models.VisualSearchSession{
		SearchID:             99901,
		AdminUserID:          9001,
		SourceMediaID:        1001,
		SourceBlobID:         500,
		SourceStoragePath:    "blobs/v1/11/11/" + srcSHA + ".avif",
		SourceSHA256:         srcSHA,
		SourcePDQHash:        srcPDQ,
		SourceORBFeaturePath: "orb/v1/11/11/" + srcSHA + ".orb",
		CurrentLimit:         100,
		Status:               1,
		CreatedAt:            domain.NowMillis(),
		UpdatedAt:            domain.NowMillis(),
		ExpiresAt:            domain.NowMillis() + 3600_000,
	}
	require.NoError(b, repoRedis.SaveVisualSearchSession(ctx, sess, time.Hour))

	r := gin.New()
	r.POST("/admin/media/visual-search/:search_id/expand", func(c *gin.Context) {
		c.Set("userID", int64(9001))
		admin_handlers.ExpandVisualSearchHandler(c)
	})

	payload, err := json.Marshal(vision_models.ExpandVisualSearchInput{
		Limit: 500,
	})
	require.NoError(b, err)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		doBenchJSONRequest(b, r, http.MethodPost, "/admin/media/visual-search/99901/expand", payload)
	}
}

func BenchmarkBulkModerateVisualMatchesHandler(b *testing.B) {
	gin.SetMode(gin.TestMode)
	env := test.SetupRealBenchEnvTB(b)
	ctx := context.Background()
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	env.SeedRealDataset(b, ctx, ds)

	srcSHA := strings.Repeat("11", 32)
	sess := vision_models.VisualSearchSession{
		SearchID:          99902,
		AdminUserID:       9001,
		SourceMediaID:     1001,
		SourceBlobID:      500,
		SourceStoragePath: "blobs/v1/11/11/" + srcSHA + ".avif",
		SourceSHA256:      srcSHA,
		CurrentLimit:      100,
		Status:            1,
		CreatedAt:         domain.NowMillis(),
		UpdatedAt:         domain.NowMillis(),
		ExpiresAt:         domain.NowMillis() + 3600_000,
	}
	require.NoError(b, repoRedis.SaveVisualSearchSession(ctx, sess, time.Hour))

	r := gin.New()
	r.POST("/admin/media/visual-search/:search_id/moderate", func(c *gin.Context) {
		c.Set("userID", int64(9001))
		admin_handlers.BulkModerateVisualMatchesHandler(c)
	})

	payload, err := json.Marshal(vision_models.BulkModerateVisualMatchesInput{
		MediaIDs: []int64{1001, 1002},
		Action:   vision_models.BulkModerationActionQuarantine,
		Reason:   "Benchmark moderation quarantine",
	})
	require.NoError(b, err)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		doBenchJSONRequest(b, r, http.MethodPost, "/admin/media/visual-search/99902/moderate", payload)
	}
}

func BenchmarkPreserveVisualMatchesHandler(b *testing.B) {
	gin.SetMode(gin.TestMode)
	env := test.SetupRealBenchEnvTB(b)
	ctx := context.Background()
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	env.SeedRealDataset(b, ctx, ds)
	pools := setupMinioPoolsForBench(b)

	sha := strings.Repeat("aa", 32)
	hotPath := "blobs/v1/aa/aa/" + sha + ".avif"
	pools.Hot.SeedObject(variables.DefaultPrivateBucketName, hotPath, []byte("binary-evidence-avif"))

	_, err := env.Postgres.ExecContext(ctx, `
		INSERT INTO content.media_blobs (id, sha256, storage_path, size_bytes, format, width, height, storage_status, ref_count, created_at, updated_at)
		VALUES ($1, $2, $3, 1024, 'avif', 64, 64, 1, 1, $4, $4)
		ON CONFLICT (id) DO UPDATE SET sha256 = $2, storage_path = $3
	`, int64(500), sha, hotPath, ds.NowMs)
	require.NoError(b, err)

	_, err = env.Postgres.ExecContext(ctx, `
		INSERT INTO content.media (id, owner_id, blob_id, storage_path, visibility, created_at, updated_at)
		VALUES ($1, $2, $3, $4, 1, $5, $5)
		ON CONFLICT (id) DO UPDATE SET blob_id = $3, storage_path = $4
	`, int64(1001), ds.PrimaryUserID, int64(500), hotPath, ds.NowMs)
	require.NoError(b, err)

	sess := vision_models.VisualSearchSession{
		SearchID:          99903,
		AdminUserID:       9001,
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
	require.NoError(b, repoRedis.SaveVisualSearchSession(ctx, sess, time.Hour))

	r := gin.New()
	r.POST("/admin/media/visual-search/:search_id/preserve", func(c *gin.Context) {
		c.Set("userID", int64(9001))
		admin_handlers.PreserveVisualMatchesHandler(c)
	})

	payload, err := json.Marshal(vision_models.PreserveVisualMatchesInput{
		MediaIDs:        []int64{1001},
		Reason:          "Requisition judiciaire PHAROS - scelle de preuve",
		CaseRef:         "REQ-2026-PHAROS-42",
		IncludeLCENLogs: true,
	})
	require.NoError(b, err)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		_, _ = env.Postgres.ExecContext(ctx, `DELETE FROM moderation.legal_holds WHERE target_id = $1`, int64(1001))
		b.StartTimer()
		doBenchJSONRequest(b, r, http.MethodPost, "/admin/media/visual-search/99903/preserve", payload)
	}
}
