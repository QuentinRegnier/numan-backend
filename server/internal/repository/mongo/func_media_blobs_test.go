package mongo_test

import (
	"context"
	"strings"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/mongo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo/integration/mtest"
)

func TestMongoMediaBlobsRepository(t *testing.T) {
	restore := test.ResetCollections()
	defer restore()
	ctx := context.Background()
	sha := strings.Repeat("cd", 32)

	t.Run("uninitialized_collection_returns_database_error", func(t *testing.T) {
		mongo.MediaBlobs = nil
		_, errID := mongo.MongoGetMediaBlobByID(ctx, 100)
		test.AssertDatabaseError_Mongo(t, errID)

		_, errSHA := mongo.MongoGetMediaBlobBySHA256(ctx, sha)
		test.AssertDatabaseError_Mongo(t, errSHA)

		errDel := mongo.MongoDeleteMediaBlobsByIDs([]int64{100})
		test.AssertDatabaseError_Mongo(t, errDel)
	})

	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))
	mt.Run("get_by_id_and_sha256_and_delete", func(mt *mtest.T) {
		mongo.MediaBlobs = test.NewMockCollection(mt, "content.media_blobs", nil)

		doc := bson.D{
			{Key: "id", Value: int64(5001)},
			{Key: "sha256", Value: sha},
			{Key: "storage_path", Value: "blobs/v1/cd/cd/" + sha + ".avif"},
			{Key: "size_bytes", Value: int64(4096)},
			{Key: "format", Value: "avif"},
			{Key: "width", Value: int32(800)},
			{Key: "height", Value: int32(600)},
			{Key: "storage_status", Value: int32(1)},
			{Key: "ref_count", Value: int64(2)},
			{Key: "created_at", Value: int64(1700000000000)},
			{Key: "updated_at", Value: int64(1700000000000)},
		}

		// GetByID success
		mt.AddMockResponses(mtest.CreateCursorResponse(1, "numan.content.media_blobs", mtest.FirstBatch, doc), mtest.CreateCursorResponse(0, "numan.content.media_blobs", mtest.NextBatch))
		gotByID, err := mongo.MongoGetMediaBlobByID(ctx, 5001)
		require.NoError(mt, err)
		assert.Equal(mt, int64(5001), gotByID.ID)
		assert.Equal(mt, sha, gotByID.SHA256)

		// GetBySHA256 not found
		mt.AddMockResponses(mtest.CreateCursorResponse(0, "numan.content.media_blobs", mtest.FirstBatch))
		_, errNF := mongo.MongoGetMediaBlobBySHA256(ctx, sha)
		test.AssertNotFoundError_Mongo(mt, errNF, numan_error.CodeNotFound)

		// Delete empty slice -> no-op
		require.NoError(mt, mongo.MongoDeleteMediaBlobsByIDs(nil))

		// Delete batch -> ok
		mt.AddMockResponses(bson.D{{Key: "ok", Value: 1}, {Key: "n", Value: 2}})
		require.NoError(mt, mongo.MongoDeleteMediaBlobsByIDs([]int64{5001, 5002}))
	})
}
