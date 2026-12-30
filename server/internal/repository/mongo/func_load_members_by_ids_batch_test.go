package mongo_test

import (
	"context"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/mongo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo/integration/mtest"
)

func TestLoadMembersByIDsBatch(t *testing.T) {
	defer test.ResetCollections()
	ctx := context.Background()

	// 1. Empty slice short-circuit
	empty, err := mongo.MongoLoadMembersByIDsBatch(ctx, 10, nil)
	require.NoError(t, err)
	assert.Empty(t, empty)

	// 2. Uninitialized collections
	mongo.Members = nil
	mongo.Messages = nil
	_, err = mongo.MongoLoadMembersByIDsBatch(ctx, 10, []int64{1, 2})
	test.AssertDatabaseError_Mongo(t, err)

	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))

	// 3. Single ID not found -> empty map, no error
	mt.Run("Single ID not found returns empty map", func(mt *mtest.T) {
		mongo.Members = test.NewMockCollection(mt, "members", nil)
		mongo.Messages = test.NewMockCollection(mt, "messages", nil)
		mt.AddMockResponses(mtest.CreateCursorResponse(0, "test.members", mtest.FirstBatch))

		res, err := mongo.MongoLoadMembersByIDsBatch(ctx, 10, []int64{20})
		require.NoError(mt, err)
		assert.Empty(mt, res)
	})

	// 4. Batch Find DB error
	mt.Run("Batch DB query error", func(mt *mtest.T) {
		mongo.Members = test.NewMockCollection(mt, "members", nil)
		mongo.Messages = test.NewMockCollection(mt, "messages", nil)
		mt.AddMockResponses(mtest.CreateCommandErrorResponse(mtest.CommandError{Code: 96, Message: "find failed"}))

		_, err := mongo.MongoLoadMembersByIDsBatch(ctx, 10, []int64{20, 21})
		test.AssertDatabaseError_Mongo(mt, err)
	})

	// 5. Batch Find empty -> returns empty map without recount
	mt.Run("Batch empty result skips recount", func(mt *mtest.T) {
		mongo.Members = test.NewMockCollection(mt, "members", nil)
		mongo.Messages = test.NewMockCollection(mt, "messages", nil)
		mt.AddMockResponses(mtest.CreateCursorResponse(0, "test.members", mtest.FirstBatch))

		res, err := mongo.MongoLoadMembersByIDsBatch(ctx, 10, []int64{20, 21})
		require.NoError(mt, err)
		assert.Empty(mt, res)
	})

	// 6. Batch Find with fresh members (no recount needed)
	mt.Run("Batch fresh members skip recount", func(mt *mtest.T) {
		mongo.Members = test.NewMockCollection(mt, "members", nil)
		mongo.Messages = test.NewMockCollection(mt, "messages", nil)
		nowMs := domain.NowMillis()
		mt.AddMockResponses(mtest.CreateCursorResponse(0, "test.members", mtest.FirstBatch,
			bson.D{
				{Key: "id", Value: int64(101)},
				{Key: "conversation_id", Value: int64(10)},
				{Key: "user_id", Value: int64(20)},
				{Key: "unread_count", Value: int32(3)},
				{Key: "updated_at", Value: nowMs},
			},
			bson.D{
				{Key: "id", Value: int64(102)},
				{Key: "conversation_id", Value: int64(10)},
				{Key: "user_id", Value: int64(21)},
				{Key: "unread_count", Value: int32(5)},
				{Key: "updated_at", Value: nowMs},
			},
		))

		res, err := mongo.MongoLoadMembersByIDsBatch(ctx, 10, []int64{20, 21})
		require.NoError(mt, err)
		require.Len(mt, res, 2)
		assert.Equal(mt, 3, res[20].UnreadCount)
		assert.Equal(mt, 5, res[21].UnreadCount)
	})

	// 7. Batch Find with stale/zero members returns stored unread_count directly (NL-4: zero Messages aggregate recount)
	mt.Run("Batch stale members return stored unread_count without aggregate recount", func(mt *mtest.T) {
		mongo.Members = test.NewMockCollection(mt, "members", nil)
		mongo.Messages = test.NewMockCollection(mt, "messages", nil)
		nowMs := domain.NowMillis()
		staleMs := nowMs - 60_000
		mt.AddMockResponses(
			mtest.CreateCursorResponse(0, "test.members", mtest.FirstBatch,
				bson.D{
					{Key: "id", Value: int64(201)},
					{Key: "conversation_id", Value: int64(10)},
					{Key: "user_id", Value: int64(20)},
					{Key: "unread_count", Value: int32(2)},
					{Key: "updated_at", Value: staleMs},
				},
				bson.D{
					{Key: "id", Value: int64(202)},
					{Key: "conversation_id", Value: int64(10)},
					{Key: "user_id", Value: int64(21)},
					{Key: "unread_count", Value: int32(7)},
					{Key: "updated_at", Value: nowMs},
				},
				bson.D{
					{Key: "id", Value: int64(203)},
					{Key: "conversation_id", Value: int64(10)},
					{Key: "user_id", Value: int64(22)},
					{Key: "unread_count", Value: int32(0)},
					{Key: "updated_at", Value: nowMs},
				},
			),
		)

		res, err := mongo.MongoLoadMembersByIDsBatch(ctx, 10, []int64{20, 21, 22})
		require.NoError(mt, err)
		require.Len(mt, res, 3)
		assert.Equal(mt, 2, res[20].UnreadCount)
		assert.Equal(mt, 7, res[21].UnreadCount)
		assert.Equal(mt, 0, res[22].UnreadCount)
	})

	// 8. Batch aggregate recount fails gracefully (still returns loaded members)
	mt.Run("Batch aggregate recount failure degrades gracefully", func(mt *mtest.T) {
		mongo.Members = test.NewMockCollection(mt, "members", nil)
		mongo.Messages = test.NewMockCollection(mt, "messages", nil)
		staleMs := domain.NowMillis() - 60_000
		mt.AddMockResponses(
			mtest.CreateCursorResponse(0, "test.members", mtest.FirstBatch,
				bson.D{
					{Key: "id", Value: int64(301)},
					{Key: "conversation_id", Value: int64(10)},
					{Key: "user_id", Value: int64(20)},
					{Key: "unread_count", Value: int32(1)},
					{Key: "updated_at", Value: staleMs},
				},
				bson.D{
					{Key: "id", Value: int64(302)},
					{Key: "conversation_id", Value: int64(10)},
					{Key: "user_id", Value: int64(21)},
					{Key: "unread_count", Value: int32(0)},
					{Key: "updated_at", Value: staleMs},
				},
			),
			mtest.CreateCommandErrorResponse(mtest.CommandError{Code: 96, Message: "aggregate failed"}),
		)

		res, err := mongo.MongoLoadMembersByIDsBatch(ctx, 10, []int64{20, 21})
		require.NoError(mt, err)
		require.Len(mt, res, 2)
		assert.Equal(mt, 1, res[20].UnreadCount)
		assert.Equal(mt, 0, res[21].UnreadCount)
	})
}
