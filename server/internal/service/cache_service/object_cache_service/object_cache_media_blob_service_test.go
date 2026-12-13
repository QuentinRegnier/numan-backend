package object_cache_service_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/media_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMediaBlobObjectCache_CRUDAndAtomicClaim(t *testing.T) {
	_ = test.SetupTestRedis(t)
	ctx := context.Background()
	now := domain.NowMillis()
	sha := strings.Repeat("ab", 32)

	blob := media_models.MediaBlobPayload{
		ID:            7001,
		SHA256:        sha,
		StoragePath:   "blobs/v1/ab/ab/" + sha + ".avif",
		SizeBytes:     2048,
		Format:        "avif",
		Width:         640,
		Height:        480,
		StorageStatus: variables.MediaBlobStatusActive,
		RefCount:      1,
		CreatedAt:     now,
		UpdatedAt:     now,
	}

	// Miss before set
	_, errMiss := object_cache_service.GetMediaBlobBySHA256FromObjectCache(ctx, sha)
	require.Error(t, errMiss)

	// Atomic claim wins first, loses second
	claimed1, id1, err1 := object_cache_service.ClaimMediaBlobSHA256InObjectCache(ctx, sha, 7001)
	require.NoError(t, err1)
	assert.True(t, claimed1)
	assert.Equal(t, int64(7001), id1)

	claimed2, id2, err2 := object_cache_service.ClaimMediaBlobSHA256InObjectCache(ctx, sha, 7002)
	require.NoError(t, err2)
	assert.False(t, claimed2)
	assert.Equal(t, int64(7001), id2)

	// Set & read by ID and SHA-256
	require.NoError(t, object_cache_service.SetMediaBlobInObjectCache(ctx, blob))

	gotByID, errByID := object_cache_service.GetMediaBlobFromObjectCache(ctx, 7001)
	require.NoError(t, errByID)
	assert.Equal(t, blob, gotByID)

	gotBySHA, errBySHA := object_cache_service.GetMediaBlobBySHA256FromObjectCache(ctx, strings.ToUpper(sha))
	require.NoError(t, errBySHA)
	assert.Equal(t, blob, gotBySHA)

	// Lock acquire / conflict / release
	locked1, errL1 := object_cache_service.AcquireMediaBlobUploadLock(ctx, sha, 5*time.Second)
	require.NoError(t, errL1)
	assert.True(t, locked1)

	locked2, errL2 := object_cache_service.AcquireMediaBlobUploadLock(ctx, sha, 5*time.Second)
	require.NoError(t, errL2)
	assert.False(t, locked2)

	require.NoError(t, object_cache_service.ReleaseMediaBlobUploadLock(ctx, sha))

	// Delete evicts both ID and SHA-256 index
	require.NoError(t, object_cache_service.DeleteMediaBlobFromObjectCache(ctx, 7001, sha))
	_, errGoneID := object_cache_service.GetMediaBlobFromObjectCache(ctx, 7001)
	assert.Error(t, errGoneID)
	_, errGoneSHA := object_cache_service.GetMediaBlobBySHA256FromObjectCache(ctx, sha)
	assert.Error(t, errGoneSHA)
}
