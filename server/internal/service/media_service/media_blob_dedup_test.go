package media_service_test

import (
	"bytes"
	"context"
	"database/sql/driver"
	"strings"
	"sync"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	infraMinio "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/minio"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/media_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestUploadMedia_PhysicalBlobDeduplicationSequentialAndRollbackSafety(t *testing.T) {
	fakeRedis := test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(1))
	fakeMinio, minioClient := test.SetupTestMinio(t)
	origMinio := infraMinio.MinioClient
	infraMinio.MinioClient = minioClient
	t.Cleanup(func() { infraMinio.MinioClient = origMinio })
	t.Setenv("MINIO_BUCKET_NAME", "dedup-bucket")

	ctx := context.Background()

	// 1. User 101 uploads image -> creates 1 physical blob under blobs/v1/...
	require.NoError(t, media_service.UploadMediaWithStatusAndIAScore(dummyPNGReader(t), 101, 1001, variables.MediaVisibilityPending, 0.05))

	// 2. User 202 uploads identical image -> distinct MediaID, SAME BlobID and SAME StoragePath, 1 single S3 object
	require.NoError(t, media_service.UploadMediaWithStatusAndIAScore(dummyPNGReader(t), 202, 2002, variables.MediaVisibilityPending, 0.10))

	m1, err1 := object_cache_service.GetMediaFromObjectCache(ctx, 1001)
	require.NoError(t, err1)
	m2, err2 := object_cache_service.GetMediaFromObjectCache(ctx, 2002)
	require.NoError(t, err2)

	assert.NotEqual(t, m1.ID, m2.ID)
	assert.Equal(t, int64(101), m1.OwnerID)
	assert.Equal(t, int64(202), m2.OwnerID)
	assert.Greater(t, m1.BlobID, int64(0))
	assert.Equal(t, m1.BlobID, m2.BlobID, "both logical media records must point to the exact same physical blob_id")
	assert.Equal(t, m1.StoragePath, m2.StoragePath)
	assert.True(t, strings.HasPrefix(m1.StoragePath, variables.MediaBlobsStoragePrefix))
	assert.Len(t, fakeMinio.Buckets["dedup-bucket"], 1, "only 1 physical S3 object must exist for identical uploads")

	// 3. User 303 uploads the same image while EnqueueDB fails -> rollback MUST NOT delete the shared S3 object!
	fakeRedis.SetFailCmd("RPUSH", numan_error.New("queue temporarily down"))
	err3 := media_service.UploadMediaWithStatusAndIAScore(dummyPNGReader(t), 303, 3003, variables.MediaVisibilityPending, 0.0)
	fakeRedis.SetFailCmd("RPUSH", nil)
	require.Error(t, err3)

	assert.True(t, fakeMinio.HasObject("dedup-bucket", m1.StoragePath), "rollback on a duplicate upload MUST preserve the shared S3 blob")
	_, errM3 := object_cache_service.GetMediaFromObjectCache(ctx, 3003)
	assert.Error(t, errM3, "failed media 3003 must be evicted from L1")
}

func TestUploadMedia_ConcurrentSameImageDeduplication(t *testing.T) {
	_ = test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(1))
	fakeMinio, minioClient := test.SetupTestMinio(t)
	origMinio := infraMinio.MinioClient
	infraMinio.MinioClient = minioClient
	t.Cleanup(func() { infraMinio.MinioClient = origMinio })
	t.Setenv("MINIO_BUCKET_NAME", "concurrent-bucket")

	// Prepare identical PNG bytes once
	pngReader := dummyPNGReader(t)
	pngBytes := make([]byte, pngReader.Len())
	_, errRead := pngReader.Read(pngBytes)
	require.NoError(t, errRead)

	const workers = 8
	var wg sync.WaitGroup
	errs := make([]error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			errs[idx] = media_service.UploadMediaWithStatusAndIAScore(
				bytes.NewReader(pngBytes),
				int64(1000+idx),
				int64(5000+idx),
				variables.MediaVisibilityPending,
				0.01,
			)
		}(i)
	}
	wg.Wait()

	ctx := context.Background()
	var canonicalBlobID int64
	var canonicalPath string
	for i := 0; i < workers; i++ {
		require.NoError(t, errs[i])
		m, errGet := object_cache_service.GetMediaFromObjectCache(ctx, int64(5000+i))
		require.NoError(t, errGet)
		require.Greater(t, m.BlobID, int64(0))
		if i == 0 {
			canonicalBlobID = m.BlobID
			canonicalPath = m.StoragePath
		} else {
			assert.Equal(t, canonicalBlobID, m.BlobID, "concurrent uploads must converge on one canonical blob_id")
			assert.Equal(t, canonicalPath, m.StoragePath)
		}
	}
	assert.Len(t, fakeMinio.Buckets["concurrent-bucket"], 1, "concurrent identical uploads must produce exactly 1 S3 object")
}

func TestUploadMedia_PostgresCanonicalResolutionAndPurgingReactivation(t *testing.T) {
	_ = test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(1))
	fakeMinio, minioClient := test.SetupTestMinio(t)
	origMinio := infraMinio.MinioClient
	infraMinio.MinioClient = minioClient
	t.Cleanup(func() { infraMinio.MinioClient = origMinio })
	t.Setenv("MINIO_BUCKET_NAME", "pg-dedup-bucket")

	resolveCols := []string{
		"id", "sha256", "storage_path", "size_bytes", "format",
		"width", "height", "storage_status", "ref_count",
		"grace_until", "purge_claimed_at", "created_at", "updated_at",
		"was_created", "prev_storage_status",
	}

	resolveCalls := 0
	test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
		if strings.Contains(query, "content.func_get_media_blob_by_sha256") {
			return test.NewMockRows(resolveCols[:13], nil), nil
		}
		if strings.Contains(query, "content.func_resolve_or_create_media_blob") {
			resolveCalls++
			shaArg := args[1].Value.(string)
			pathArg := args[2].Value.(string)
			sizeArg := args[3].Value.(int64)
			return test.NewMockRows(resolveCols, [][]driver.Value{
				{int64(77777), shaArg, pathArg, sizeArg, "avif", int64(8), int64(8), int64(1), int64(resolveCalls), int64(0), int64(0), int64(1700000000000), int64(1700000000000), resolveCalls == 1, int64(0)},
			}), nil
		}
		return test.NewMockRows(nil, nil), nil
	}, nil)

	require.NoError(t, media_service.UploadMediaWithStatusAndIAScore(dummyPNGReader(t), 11, 9001, variables.MediaVisibilityPending, 0.0))
	require.NoError(t, media_service.UploadMediaWithStatusAndIAScore(dummyPNGReader(t), 12, 9002, variables.MediaVisibilityPending, 0.0))

	ctx := context.Background()
	m1, err1 := object_cache_service.GetMediaFromObjectCache(ctx, 9001)
	require.NoError(t, err1)
	m2, err2 := object_cache_service.GetMediaFromObjectCache(ctx, 9002)
	require.NoError(t, err2)

	assert.Equal(t, int64(77777), m1.BlobID)
	assert.Equal(t, int64(77777), m2.BlobID)
	assert.Equal(t, 2, resolveCalls)
	assert.Len(t, fakeMinio.Buckets["pg-dedup-bucket"], 1)
}
