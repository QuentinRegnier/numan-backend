package media_service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/minio"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRemovePhysicalMediaBatch_ProtectsStaticZeroStatAndTracksFailures(t *testing.T) {
	ctx := context.Background()
	pools := test.SetupTestMinioPools(t)

	bucket := variables.DefaultPrivateBucketName
	pubBucket := variables.DefaultPublicBucketName

	pools.Hot.SeedObject(bucket, "users/1/post1.avif", []byte("img1"))
	pools.Hot.SeedObject(bucket, "users/1/fail.avif", []byte("img-fail"))
	pools.Hot.SeedObject(bucket, "maps/tiles/world.pmtiles", []byte("protected-map"))
	pools.Hot.SeedObject(bucket, "static/logo.png", []byte("protected-static"))
	pools.Hot.SeedObject(pubBucket, "articles/10/cover.avif", []byte("article-cover"))

	// Inject failure on one key only
	pools.Hot.SetFailKey("users/1/fail.avif", true)

	succeeded, failed := RemovePhysicalMediaBatch(ctx, []string{
		"users/1/post1.avif",
		"users/1/missing_idempotent.avif", // Does not exist -> NoSuchKey treated as success
		"users/1/fail.avif",
		"maps/tiles/world.pmtiles",
		"static/logo.png",
		"articles/10/cover.avif",
	})

	// Scaleway S3 cost rule: ZERO StatObject calls before delete
	assert.Equal(t, int64(0), pools.Hot.StatCalls.Load(), "must never call StatObject before RemoveObjects")

	// Succeeded contains deleted + idempotent missing + article cover
	assert.Contains(t, succeeded, "users/1/post1.avif")
	assert.Contains(t, succeeded, "users/1/missing_idempotent.avif")
	assert.Contains(t, succeeded, "articles/10/cover.avif")

	// Failed contains only the injected failure
	require.Len(t, failed, 1)
	assert.Contains(t, failed, "users/1/fail.avif")

	// Physical verification in FakeMinioServer
	assert.False(t, pools.Hot.HasObject(bucket, "users/1/post1.avif"))
	assert.False(t, pools.Hot.HasObject(pubBucket, "articles/10/cover.avif"))
	assert.True(t, pools.Hot.HasObject(bucket, "users/1/fail.avif"), "failed object must remain untouched")
	assert.True(t, pools.Hot.HasObject(bucket, "maps/tiles/world.pmtiles"), "maps/ prefix MUST NEVER be deleted")
	assert.True(t, pools.Hot.HasObject(bucket, "static/logo.png"), "static/ prefix MUST NEVER be deleted")
}

func TestLegalVault_CopyWithSHA256AndBatchDeleteZeroListObjects(t *testing.T) {
	ctx := context.Background()
	pools := test.SetupTestMinioPools(t)

	hotBucket := variables.DefaultPrivateBucketName
	vaultBucket := minio.LegalVaultBucketName()
	rawMedia := []byte("AVIF-BINARY-EVIDENCE-PAYLOAD-987654321")
	expectedHash := sha256.Sum256(rawMedia)
	expectedHex := hex.EncodeToString(expectedHash[:])

	pools.Hot.SeedObject(hotBucket, "users/42/evidence.avif", rawMedia)

	vaultPath, shaHex, err := CopyToLegalVault(ctx, "users/42/evidence.avif", "holds", 777, 999)
	require.NoError(t, err)
	assert.Equal(t, "holds/777/999.avif", vaultPath)
	assert.Equal(t, expectedHex, shaHex)

	// Verify binary integrity on isolated minio-legal-vault pool
	stored, ok := pools.LegalVault.GetObjectBytes(vaultBucket, vaultPath)
	require.True(t, ok, "copied binary media must exist in isolated legal vault pool")
	assert.Equal(t, rawMedia, stored)

	// Batch delete from Legal Vault driven by PG paths: ZERO ListObjects calls allowed
	succeeded, failed := RemoveFromLegalVaultBatch(ctx, []string{vaultPath, "holds/777/already_gone.avif"})
	assert.Empty(t, failed)
	assert.Len(t, succeeded, 2)
	assert.False(t, pools.LegalVault.HasObject(vaultBucket, vaultPath))
	assert.Equal(t, int64(0), pools.LegalVault.ListCalls.Load(), "must NEVER call ListObjects on minio-legal-vault")
	assert.Equal(t, int64(0), pools.LegalVault.StatCalls.Load(), "must NEVER call StatObject on minio-legal-vault")
}

func TestPurgeUserMediaPrefix_GatedByDynamicVariable(t *testing.T) {
	ctx := context.Background()
	pools := test.SetupTestMinioPools(t)

	origFlag := variables.S3EnablePrefixSweepOnAccountDelete
	t.Cleanup(func() { variables.S3EnablePrefixSweepOnAccountDelete = origFlag })

	bucket := variables.DefaultPrivateBucketName
	pools.Hot.SeedObject(bucket, "users/55/a.avif", []byte("a"))
	pools.Hot.SeedObject(bucket, "users/55/b.avif", []byte("b"))
	pools.Hot.SeedObject(bucket, "users/99/other.avif", []byte("other"))

	// Default false -> zero ListObjects calls (zero Scaleway S3 charge)
	variables.S3EnablePrefixSweepOnAccountDelete = false
	count, err := PurgeUserMediaPrefix(ctx, 55)
	require.NoError(t, err)
	assert.Equal(t, 0, count)
	assert.Equal(t, int64(0), pools.Hot.ListCalls.Load())
	assert.True(t, pools.Hot.HasObject(bucket, "users/55/a.avif"))

	// Explicitly enabled -> sweeps ONLY users/55/
	variables.S3EnablePrefixSweepOnAccountDelete = true
	count, err = PurgeUserMediaPrefix(ctx, 55)
	require.NoError(t, err)
	assert.Equal(t, 2, count)
	assert.Equal(t, int64(1), pools.Hot.ListCalls.Load())
	assert.False(t, pools.Hot.HasObject(bucket, "users/55/a.avif"))
	assert.False(t, pools.Hot.HasObject(bucket, "users/55/b.avif"))
	assert.True(t, pools.Hot.HasObject(bucket, "users/99/other.avif"), "other user media must remain untouched")
}
