package mongo_test

import (
	"context"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/mongo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo/integration/mtest"
)

func TestMongoGetMember(t *testing.T) {
	defer test.ResetCollections()

	ctx := context.Background()

	// 1. Uninitialized
	mongo.Members = nil
	mongo.Messages = nil
	m, err := mongo.MongoGetMember(ctx, 10, 20)
	assert.Empty(t, m.ID)
	test.AssertDatabaseError_Mongo(t, err)

	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))

	// 2. DB query error
	mt.Run("DB query error", func(mt *mtest.T) {
		mongo.Members = test.NewMockCollection(mt, "members", nil)
		mongo.Messages = test.NewMockCollection(mt, "messages", nil)
		mt.AddMockResponses(mtest.CreateCommandErrorResponse(mtest.CommandError{Code: 96, Message: "find failed"}))

		m, err := mongo.MongoGetMember(ctx, 10, 20)
		assert.Empty(mt, m.ID)
		test.AssertDatabaseError_Mongo(mt, err)
	})

	// 3. Not found
	mt.Run("Not found (empty results)", func(mt *mtest.T) {
		mongo.Members = test.NewMockCollection(mt, "members", nil)
		mongo.Messages = test.NewMockCollection(mt, "messages", nil)
		mt.AddMockResponses(mtest.CreateCursorResponse(0, "test.members", mtest.FirstBatch))

		m, err := mongo.MongoGetMember(ctx, 10, 20)
		assert.Empty(mt, m.ID)
		test.AssertNotFoundError_Mongo(mt, err, numan_error.CodeNotFound)
	})

	// 4. Deserialization error
	mt.Run("Deserialization error", func(mt *mtest.T) {
		mongo.Members = test.NewMockCollection(mt, "members", nil)
		mongo.Messages = test.NewMockCollection(mt, "messages", nil)
		mt.AddMockResponses(mtest.CreateCursorResponse(0, "test.members", mtest.FirstBatch, bson.D{
			{Key: "id", Value: "invalid_id_type"},
		}))

		m, err := mongo.MongoGetMember(ctx, 10, 20)
		assert.Empty(mt, m.ID)
		test.AssertDatabaseError_Mongo(mt, err)
	})

	// 5. Success
	mt.Run("Success with recount", func(mt *mtest.T) {
		mongo.Members = test.NewMockCollection(mt, "members", nil)
		mongo.Messages = test.NewMockCollection(mt, "messages", nil)

		nowMillis := domain.NowMillis()
		mt.AddMockResponses(
			// Member find
			mtest.CreateCursorResponse(0, "test.members", mtest.FirstBatch, bson.D{
				{Key: "id", Value: int64(101)},
				{Key: "conversation_id", Value: int64(10)},
				{Key: "user_id", Value: int64(20)},
				{Key: "unread_count", Value: int32(2)},
				{Key: "updated_at", Value: nowMillis},
			}),
		)

		m, err := mongo.MongoGetMember(ctx, 10, 20)
		require.NoError(mt, err)
		assert.Equal(mt, int64(101), m.ID)
		assert.Equal(mt, 2, m.UnreadCount)
	})

	// 6. Success when smart recount CountDocuments fails (logged warning, member still returned)
	mt.Run("Success when smart recount fails", func(mt *mtest.T) {
		mongo.Members = test.NewMockCollection(mt, "members", nil)
		mongo.Messages = test.NewMockCollection(mt, "messages", nil)

		mt.AddMockResponses(
			mtest.CreateCursorResponse(0, "test.members", mtest.FirstBatch, bson.D{
				{Key: "id", Value: int64(102)},
				{Key: "conversation_id", Value: int64(10)},
				{Key: "user_id", Value: int64(20)},
				{Key: "unread_count", Value: int32(0)},
				{Key: "updated_at", Value: int64(1)},
			}),
			mtest.CreateCommandErrorResponse(mtest.CommandError{Code: 96, Message: "count failed"}),
		)

		m, err := mongo.MongoGetMember(ctx, 10, 20)
		require.NoError(mt, err)
		assert.Equal(mt, int64(102), m.ID)
		assert.Equal(mt, 0, m.UnreadCount)
	})
}
