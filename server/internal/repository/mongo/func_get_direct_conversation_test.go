package mongo_test

import (
	"context"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/mongo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo/integration/mtest"
)

func TestMongoGetDirectConversation(t *testing.T) {
	defer test.ResetCollections()

	ctx := context.Background()

	// 1. Uninitialized
	mongo.Members = nil
	mongo.Conversations = nil
	c, err := mongo.MongoGetDirectConversation(ctx, 1, 2)
	assert.Empty(t, c.ID)
	test.AssertDatabaseError_Mongo(t, err)

	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))

	// 2. Same user ID returns NotFound immediately
	mt.Run("Identical user IDs return NotFound", func(mt *mtest.T) {
		mongo.Members = test.NewMockCollection(mt, "members", nil)
		mongo.Conversations = test.NewMockCollection(mt, "conversations", nil)

		c, err := mongo.MongoGetDirectConversation(ctx, 7, 7)
		assert.Empty(mt, c.ID)
		test.AssertNotFoundError_Mongo(mt, err, numan_error.CodeNotFound)
	})

	// 3. Aggregate DB error
	mt.Run("Aggregate DB error", func(mt *mtest.T) {
		mongo.Members = test.NewMockCollection(mt, "members", nil)
		mongo.Conversations = test.NewMockCollection(mt, "conversations", nil)
		mt.AddMockResponses(mtest.CreateCommandErrorResponse(mtest.CommandError{Code: 96, Message: "aggregate failed"}))

		c, err := mongo.MongoGetDirectConversation(ctx, 1, 2)
		assert.Empty(mt, c.ID)
		test.AssertDatabaseError_Mongo(mt, err)
	})

	// 4. Not found (empty results)
	mt.Run("Not found (empty results)", func(mt *mtest.T) {
		mongo.Members = test.NewMockCollection(mt, "members", nil)
		mongo.Conversations = test.NewMockCollection(mt, "conversations", nil)
		mt.AddMockResponses(mtest.CreateCursorResponse(0, "test.members", mtest.FirstBatch))

		c, err := mongo.MongoGetDirectConversation(ctx, 1, 2)
		assert.Empty(mt, c.ID)
		test.AssertNotFoundError_Mongo(mt, err, numan_error.CodeNotFound)
	})

	// 5. Invalid conv field type / deserialization error
	mt.Run("Invalid conv field type", func(mt *mtest.T) {
		mongo.Members = test.NewMockCollection(mt, "members", nil)
		mongo.Conversations = test.NewMockCollection(mt, "conversations", nil)
		mt.AddMockResponses(mtest.CreateCursorResponse(0, "test.members", mtest.FirstBatch, bson.D{
			{Key: "conv", Value: "not_a_document"},
		}))

		c, err := mongo.MongoGetDirectConversation(ctx, 1, 2)
		assert.Empty(mt, c.ID)
		test.AssertDatabaseError_Mongo(mt, err)
	})

	// 6. Deserialization error
	mt.Run("Deserialization error", func(mt *mtest.T) {
		mongo.Members = test.NewMockCollection(mt, "members", nil)
		mongo.Conversations = test.NewMockCollection(mt, "conversations", nil)
		mt.AddMockResponses(mtest.CreateCursorResponse(0, "test.members", mtest.FirstBatch, bson.D{
			{Key: "conv", Value: bson.D{{Key: "id", Value: "not_an_int"}}},
		}))

		c, err := mongo.MongoGetDirectConversation(ctx, 1, 2)
		assert.Empty(mt, c.ID)
		test.AssertDatabaseError_Mongo(mt, err)
	})

	// 7. Success
	mt.Run("Success", func(mt *mtest.T) {
		mongo.Members = test.NewMockCollection(mt, "members", nil)
		mongo.Conversations = test.NewMockCollection(mt, "conversations", nil)
		mt.AddMockResponses(mtest.CreateCursorResponse(0, "test.members", mtest.FirstBatch, bson.D{
			{Key: "conv", Value: bson.D{
				{Key: "id", Value: int64(42)},
				{Key: "title", Value: "Private Chat"},
			}},
		}))

		c, err := mongo.MongoGetDirectConversation(ctx, 1, 2)
		require.NoError(mt, err)
		assert.Equal(mt, int64(42), c.ID)
		assert.Equal(mt, "Private Chat", c.Title)
	})
}
