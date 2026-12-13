package worker

import (
	"context"
	"database/sql/driver"
	"strings"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/media_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/mongo"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo/integration/mtest"
)

func TestProcessMediaCleanup_DoesNotDeleteSharedBlobFromS3(t *testing.T) {
	ctx := context.Background()
	test.SetupTestRedis(t)
	pools := test.SetupTestMinioPools(t)

	bucket := variables.DefaultPrivateBucketName
	sharedBlobPath := "blobs/v1/aa/bb/" + strings.Repeat("a", 64) + ".avif"
	pools.Hot.SeedObject(bucket, sharedBlobPath, []byte("shared-avif"))
	require.NoError(t, object_cache_service.SetMediaInObjectCache(ctx, media_models.MediaPayload{
		ID:          401,
		OwnerID:     7,
		BlobID:      9001,
		StoragePath: sharedBlobPath,
		Visibility:  variables.MediaVisibilitySoftDeleted,
	}))

	var confirmedArg string
	test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
		if strings.Contains(query, "content.func_claim_media_for_hard_delete") {
			return test.NewMockRows([]string{"id", "blob_id", "storage_path"}, [][]driver.Value{
				{int64(401), int64(9001), sharedBlobPath},
			}), nil
		}
		if strings.Contains(query, "content.func_confirm_media_hard_delete") {
			if len(args) == 1 {
				confirmedArg, _ = args[0].Value.(string)
			}
			return test.NewMockRows([]string{"func_confirm_media_hard_delete"}, [][]driver.Value{{int64(1)}}), nil
		}
		return test.NewMockRows(nil, nil), nil
	}, nil)

	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))
	mt.Run("logical media deleted while physical S3 blob stays intact", func(mt *mtest.T) {
		origMedia := mongo.Media
		defer func() { mongo.Media = origMedia }()
		mongo.Media = &mongo.Collection{Name: "content.media", DB: mt.DB}
		mt.AddMockResponses(bson.D{{Key: "ok", Value: 1}, {Key: "n", Value: 1}})

		processMediaCleanup(ctx)

		assert.Equal(mt, "{401}", confirmedArg, "logical content.media row 401 must be confirmed deleted")
		assert.True(mt, pools.Hot.HasObject(bucket, sharedBlobPath), "shared physical blob MUST NOT be deleted from S3 during content.media cleanup")
		assert.Equal(mt, int64(0), pools.Hot.DelCalls.Load(), "zero S3 delete calls expected for blob-backed media")
		_, errL1 := object_cache_service.GetMediaFromObjectCache(ctx, 401)
		assert.Error(mt, errL1, "logical media 401 must be evicted from L1")
	})
}

func TestProcessMediaBlobCleanup_TwoPhaseAntiOrphanAndPartialS3Failure(t *testing.T) {
	ctx := context.Background()
	test.SetupTestRedis(t)
	pools := test.SetupTestMinioPools(t)

	bucket := variables.DefaultPrivateBucketName
	shaOk := strings.Repeat("11", 32)
	shaFail := strings.Repeat("22", 32)
	shaMarked := strings.Repeat("33", 32)
	pathOk := "blobs/v1/11/11/" + shaOk + ".avif"
	pathFail := "blobs/v1/22/22/" + shaFail + ".avif"
	pathProtected := "maps/protected.pmtiles"

	pools.Hot.SeedObject(bucket, pathOk, []byte("ok-blob"))
	pools.Hot.SeedObject(bucket, pathFail, []byte("fail-blob"))
	pools.Hot.SeedObject(bucket, pathProtected, []byte("protected-map"))
	pools.Hot.SetFailKey(pathFail, true)

	now := domain.NowMillis()
	for _, b := range []media_models.MediaBlobPayload{
		{ID: 801, SHA256: shaOk, StoragePath: pathOk, SizeBytes: 7, Format: "avif", Width: 8, Height: 8, StorageStatus: variables.MediaBlobStatusPurging, CreatedAt: now, UpdatedAt: now},
		{ID: 802, SHA256: shaFail, StoragePath: pathFail, SizeBytes: 9, Format: "avif", Width: 8, Height: 8, StorageStatus: variables.MediaBlobStatusPurging, CreatedAt: now, UpdatedAt: now},
		{ID: 803, SHA256: shaMarked, StoragePath: "blobs/v1/33/33/" + shaMarked + ".avif", SizeBytes: 9, Format: "avif", Width: 8, Height: 8, StorageStatus: variables.MediaBlobStatusActive, CreatedAt: now, UpdatedAt: now},
	} {
		require.NoError(t, object_cache_service.SetMediaBlobInObjectCache(ctx, b))
	}

	var confirmedArg string
	test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
		switch {
		case strings.Contains(query, "content.func_mark_unreferenced_media_blobs_for_gc"):
			return test.NewMockRows([]string{"id", "sha256"}, [][]driver.Value{
				{int64(803), shaMarked},
			}), nil
		case strings.Contains(query, "content.func_claim_media_blobs_for_hard_delete"):
			return test.NewMockRows([]string{"id", "sha256", "storage_path"}, [][]driver.Value{
				{int64(801), shaOk, pathOk},
				{int64(802), shaFail, pathFail},
				{int64(804), strings.Repeat("44", 32), pathProtected},
			}), nil
		case strings.Contains(query, "content.func_confirm_media_blob_hard_delete"):
			if len(args) == 1 {
				confirmedArg, _ = args[0].Value.(string)
			}
			return test.NewMockRows([]string{"func_confirm_media_blob_hard_delete"}, [][]driver.Value{{int64(1)}}), nil
		}
		return test.NewMockRows(nil, nil), nil
	}, nil)

	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))
	mt.Run("2-phase blob GC confirms only S3-deleted blobs", func(mt *mtest.T) {
		origBlobs := mongo.MediaBlobs
		defer func() { mongo.MediaBlobs = origBlobs }()
		mongo.MediaBlobs = &mongo.Collection{Name: "content.media_blobs", DB: mt.DB}
		mt.AddMockResponses(bson.D{{Key: "ok", Value: 1}, {Key: "n", Value: 1}})

		processMediaBlobCleanup(ctx)

		assert.Equal(mt, "{801}", confirmedArg, "ONLY blob 801 (confirmed S3 deleted) may be confirmed in PostgreSQL")
		assert.False(mt, pools.Hot.HasObject(bucket, pathOk), "blob 801 must be removed from S3")
		assert.True(mt, pools.Hot.HasObject(bucket, pathFail), "blob 802 failed S3 so must remain for lease retry")
		assert.True(mt, pools.Hot.HasObject(bucket, pathProtected), "maps/ asset must NEVER be deleted")

		// Verify L1 evictions: 801 (purged) and 803 (marked for grace) evicted; 802 (failed S3) intact
		_, err801 := object_cache_service.GetMediaBlobFromObjectCache(ctx, 801)
		assert.Error(mt, err801)
		_, err803 := object_cache_service.GetMediaBlobFromObjectCache(ctx, 803)
		assert.Error(mt, err803)
		_, err802 := object_cache_service.GetMediaBlobFromObjectCache(ctx, 802)
		assert.NoError(mt, err802)
	})
}

func TestMediaAndBlobMappers_AndPostgresBatchUpsert(t *testing.T) {
	mediaMap := getMapper(redis.EntityMedia)
	require.NotNil(t, mediaMap)
	assert.Equal(t, []string{"id", "owner_id", "blob_id", "storage_path", "visibility", "ia_score", "created_at", "updated_at"}, mediaMap.Columns())
	assert.Contains(t, mediaMap.BuildUpdateQuery("tmp_media"), "COALESCE(tmp.blob_id, t.blob_id)")

	rowNullBlob, errNull := mediaMap.ToRow(media_models.MediaPayload{ID: 1, OwnerID: 2, BlobID: 0, StoragePath: "articles/a.avif"})
	require.NoError(t, errNull)
	assert.Nil(t, rowNullBlob[2], "BlobID=0 must serialize to SQL NULL")

	rowWithBlob, errWith := mediaMap.ToRow(media_models.MediaPayload{ID: 1, OwnerID: 2, BlobID: 99, StoragePath: "blobs/v1/aa/bb/x.avif"})
	require.NoError(t, errWith)
	assert.Equal(t, int64(99), rowWithBlob[2])

	blobMap := getMapper(redis.EntityMediaBlob)
	require.NotNil(t, blobMap)
	assert.Equal(t, "content.media_blobs", blobMap.TableName())

	sha := strings.Repeat("99", 32)
	upsertCalled := false
	test.SetupMockDB(t, nil, func(query string, args []driver.NamedValue) (driver.Result, error) {
		if strings.Contains(query, "content.func_upsert_media_blob") {
			upsertCalled = true
		}
		return driver.RowsAffected(1), nil
	})
	errUpsert := handleMediaBlobUpsert(context.Background(), []redis.AsyncEvent{
		{
			ID:     501,
			Type:   redis.EntityMediaBlob,
			Action: redis.ActionCreate,
			Payload: media_models.MediaBlobPayload{
				ID:            501,
				SHA256:        sha,
				StoragePath:   "blobs/v1/99/99/" + sha + ".avif",
				SizeBytes:     1234,
				Format:        "avif",
				Width:         100,
				Height:        100,
				StorageStatus: variables.MediaBlobStatusActive,
				RefCount:      1,
				CreatedAt:     1700000000000,
				UpdatedAt:     1700000000000,
			},
		},
	})
	require.NoError(t, errUpsert)
	assert.True(t, upsertCalled)
}
