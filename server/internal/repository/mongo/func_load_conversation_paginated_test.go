package mongo_test

import (
	"context"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/repository/mongo"

	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo/integration/mtest"
)

func TestMongoLoadConversationPaginated(t *testing.T) {
	defer test.ResetCollections()
	ctx := context.Background()

	// 1. mongo.Members or mongo.Conversations is nil
	mongo.Members = nil
	mongo.Conversations = nil
	results, err := mongo.MongoLoadConversationPaginated(ctx, 10, 10, 0)
	assert.Nil(t, results)
	test.AssertDatabaseError_Mongo(t, err)

	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))

	// 2. Limit <= 0 short-circuits without hitting MongoDB
	mt.Run("Non-positive limit returns empty slice", func(mt *mtest.T) {
		mongo.Members = test.NewMockCollection(mt, "members", nil)
		mongo.Conversations = test.NewMockCollection(mt, "conversations", nil)

		results, err := mongo.MongoLoadConversationPaginated(ctx, 10, 0, 0)
		require.NoError(mt, err)
		assert.NotNil(mt, results)
		assert.Empty(mt, results)
	})

	// 3. Step 1 (Members covered Find) DB error
	mt.Run("Members Find DB error", func(mt *mtest.T) {
		mongo.Members = test.NewMockCollection(mt, "members", nil)
		mongo.Conversations = test.NewMockCollection(mt, "conversations", nil)
		mt.AddMockResponses(mtest.CreateCommandErrorResponse(mtest.CommandError{Code: 96, Message: "failed"}))

		results, err := mongo.MongoLoadConversationPaginated(ctx, 10, 10, 0)
		assert.Nil(mt, results)
		test.AssertDatabaseError_Mongo(mt, err)
	})

	// 4. Empty membership result
	mt.Run("Empty result", func(mt *mtest.T) {
		mongo.Members = test.NewMockCollection(mt, "members", nil)
		mongo.Conversations = test.NewMockCollection(mt, "conversations", nil)
		mt.AddMockResponses(mtest.CreateCursorResponse(0, "test.members", mtest.FirstBatch))

		results, err := mongo.MongoLoadConversationPaginated(ctx, 10, 10, 0)
		require.NoError(mt, err)
		assert.NotNil(mt, results)
		assert.Empty(mt, results)
	})

	// 5. Step 2 (Conversations Find) DB error
	mt.Run("Conversations Find DB error", func(mt *mtest.T) {
		mongo.Members = test.NewMockCollection(mt, "members", nil)
		mongo.Conversations = test.NewMockCollection(mt, "conversations", nil)
		mt.AddMockResponses(
			mtest.CreateCursorResponse(0, "test.members", mtest.FirstBatch, bson.D{{Key: "conversation_id", Value: int64(100)}}),
			mtest.CreateCommandErrorResponse(mtest.CommandError{Code: 96, Message: "convs failed"}),
		)

		results, err := mongo.MongoLoadConversationPaginated(ctx, 10, 10, 0)
		assert.Nil(mt, results)
		test.AssertDatabaseError_Mongo(mt, err)
	})

	// 6. Deserialization error on conversations
	mt.Run("Conversation deserialization error", func(mt *mtest.T) {
		mongo.Members = test.NewMockCollection(mt, "members", nil)
		mongo.Conversations = test.NewMockCollection(mt, "conversations", nil)
		mt.AddMockResponses(
			mtest.CreateCursorResponse(0, "test.members", mtest.FirstBatch, bson.D{{Key: "conversation_id", Value: int64(100)}}),
			mtest.CreateCursorResponse(0, "test.conversations", mtest.FirstBatch, bson.D{{Key: "id", Value: "not_an_int"}}),
		)

		results, err := mongo.MongoLoadConversationPaginated(ctx, 10, 10, 0)
		assert.Nil(mt, results)
		test.AssertDatabaseError_Mongo(mt, err)
	})

	// 7. Success: preserves conversation order & drops orphan conversation missing member doc
	mt.Run("Success preserves order and INNER JOIN semantics", func(mt *mtest.T) {
		mongo.Members = test.NewMockCollection(mt, "members", nil)
		mongo.Conversations = test.NewMockCollection(mt, "conversations", nil)
		mt.AddMockResponses(
			// Step 1: covered member convIDs
			mtest.CreateCursorResponse(0, "test.members", mtest.FirstBatch,
				bson.D{{Key: "conversation_id", Value: int64(100)}},
				bson.D{{Key: "conversation_id", Value: int64(200)}},
				bson.D{{Key: "conversation_id", Value: int64(100)}}, // duplicate deduplicated
			),
			// Step 2: sorted/paginated active conversations
			mtest.CreateCursorResponse(0, "test.conversations", mtest.FirstBatch,
				bson.D{{Key: "id", Value: int64(200)}, {Key: "title", Value: "Second"}, {Key: "last_message_id", Value: int64(900)}},
				bson.D{{Key: "id", Value: int64(100)}, {Key: "title", Value: "General"}, {Key: "last_message_id", Value: int64(500)}},
			),
			// Step 3: page-only members (only conv 100 and 200)
			mtest.CreateCursorResponse(0, "test.members", mtest.FirstBatch,
				bson.D{{Key: "id", Value: int64(1)}, {Key: "conversation_id", Value: int64(100)}, {Key: "user_id", Value: int64(10)}, {Key: "unread_count", Value: int32(3)}},
				bson.D{{Key: "id", Value: int64(2)}, {Key: "conversation_id", Value: int64(200)}, {Key: "user_id", Value: int64(10)}, {Key: "unread_count", Value: int32(7)}},
			),
		)

		results, err := mongo.MongoLoadConversationPaginated(ctx, 10, 10, 0)
		require.NoError(mt, err)
		require.Len(mt, results, 2)
		assert.Equal(mt, int64(200), results[0].Conversation.ID)
		assert.Equal(mt, "Second", results[0].Conversation.Title)
		assert.Equal(mt, int64(2), results[0].Member.ID)
		assert.Equal(mt, 7, results[0].Member.UnreadCount)

		assert.Equal(mt, int64(100), results[1].Conversation.ID)
		assert.Equal(mt, "General", results[1].Conversation.Title)
		assert.Equal(mt, int64(1), results[1].Member.ID)
		assert.Equal(mt, 3, results[1].Member.UnreadCount)
	})
}
