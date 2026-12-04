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

func TestMongoGetConversation(t *testing.T) {
	defer test.ResetCollections()

	ctx := context.Background()

	// 1. mongo.Conversations is nil
	mongo.Conversations = nil
	conv, err := mongo.MongoGetConversation(ctx, 123)
	assert.Empty(t, conv.ID)
	test.AssertDatabaseError_Mongo(t, err)

	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))

	// 2. DB query error (must not double-wrap AppError from Collection.Get)
	mt.Run("DB query error", func(mt *mtest.T) {
		mongo.Conversations = test.NewMockCollection(mt, "conversations", nil)
		mt.AddMockResponses(mtest.CreateCommandErrorResponse(mtest.CommandError{Code: 96, Message: "mongo down"}))

		c, err := mongo.MongoGetConversation(ctx, 123)
		assert.Empty(mt, c.ID)
		test.AssertDatabaseError_Mongo(mt, err)
		appErr, ok := numan_error.AsAppError(err)
		require.True(mt, ok)
		_, nestedAppErr := numan_error.AsAppError(appErr.Unwrap())
		assert.False(mt, nestedAppErr, "AppError from Collection.Get must not be double-wrapped")
	})

	// 3. Not found (len(docs) == 0)
	mt.Run("Query succeeds but returns no documents", func(mt *mtest.T) {
		mongo.Conversations = test.NewMockCollection(mt, "conversations", nil)
		mt.AddMockResponses(mtest.CreateCursorResponse(0, "test.conversations", mtest.FirstBatch))

		c, err := mongo.MongoGetConversation(ctx, 456)
		assert.Empty(mt, c.ID)
		test.AssertNotFoundError_Mongo(mt, err, numan_error.CodeNotFound)
	})

	// 4. Deserialization error
	mt.Run("BSON deserialization fails", func(mt *mtest.T) {
		mongo.Conversations = test.NewMockCollection(mt, "conversations", nil)
		mt.AddMockResponses(mtest.CreateCursorResponse(0, "test.conversations", mtest.FirstBatch, bson.D{
			{Key: "id", Value: "invalid_not_int64"},
		}))

		c, err := mongo.MongoGetConversation(ctx, 789)
		assert.Empty(mt, c.ID)
		test.AssertDatabaseError_Mongo(mt, err)
	})

	// 5. Success
	mt.Run("Query succeeds and returns valid document", func(mt *mtest.T) {
		mongo.Conversations = test.NewMockCollection(mt, "conversations", nil)
		mt.AddMockResponses(mtest.CreateCursorResponse(0, "test.conversations", mtest.FirstBatch, bson.D{
			{Key: "id", Value: int64(999)},
			{Key: "title", Value: "Test Conversation"},
		}))

		c, err := mongo.MongoGetConversation(ctx, 999)
		require.NoError(mt, err)
		assert.Equal(mt, int64(999), c.ID)
		assert.Equal(mt, "Test Conversation", c.Title)
	})
}
