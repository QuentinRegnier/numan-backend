package mongo_test

import (
	"context"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/mongo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo/integration/mtest"
)

func TestMongoGetRelationStatesToTargetBatch(t *testing.T) {
	defer test.ResetCollections()
	ctx := context.Background()

	// 1. mongo.Relations is nil
	mongo.Relations = nil
	res, err := mongo.MongoGetRelationStatesToTargetBatch(ctx, []int64{10, 20}, 99)
	assert.Nil(t, res)
	test.AssertDatabaseError_Mongo(t, err)

	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))

	// 2. Empty callerIDs returns empty map without hitting Mongo
	mt.Run("Empty callerIDs", func(mt *mtest.T) {
		mongo.Relations = test.NewMockCollection(mt, "relations", nil)
		got, err := mongo.MongoGetRelationStatesToTargetBatch(ctx, nil, 99)
		require.NoError(mt, err)
		assert.Empty(mt, got)
	})

	// 3. Returns matching caller_id -> state map
	mt.Run("Found relations", func(mt *mtest.T) {
		mongo.Relations = test.NewMockCollection(mt, "relations", nil)
		mt.AddMockResponses(mtest.CreateCursorResponse(0, "test.relations", mtest.FirstBatch,
			bson.D{{Key: "caller_id", Value: int64(10)}, {Key: "state", Value: int32(2)}},
			bson.D{{Key: "caller_id", Value: int64(20)}, {Key: "state", Value: int32(-1)}},
		))

		got, err := mongo.MongoGetRelationStatesToTargetBatch(ctx, []int64{10, 20, 30}, 99)
		require.NoError(mt, err)
		assert.Equal(mt, map[int64]int{10: 2, 20: -1}, got)
	})

	// 4. DB error
	mt.Run("DB error", func(mt *mtest.T) {
		mongo.Relations = test.NewMockCollection(mt, "relations", nil)
		mt.AddMockResponses(mtest.CreateCommandErrorResponse(mtest.CommandError{Code: 96, Message: "failed"}))

		got, err := mongo.MongoGetRelationStatesToTargetBatch(ctx, []int64{10, 20}, 99)
		assert.Nil(mt, got)
		test.AssertDatabaseError_Mongo(mt, err)
	})
}
