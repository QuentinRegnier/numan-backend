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

func TestMongoGetRelationState(t *testing.T) {
	defer test.ResetCollections()

	ctx := context.Background()

	// 1. mongo.Relations is nil
	mongo.Relations = nil
	state, err := mongo.MongoGetRelationState(ctx, 10, 20)
	assert.Equal(t, 0, state)
	test.AssertDatabaseError_Mongo(t, err)

	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))

	// 2. DB error (must not double-wrap AppError from Collection.GetPaginated)
	mt.Run("DB error", func(mt *mtest.T) {
		mongo.Relations = test.NewMockCollection(mt, "relations", nil)
		mt.AddMockResponses(mtest.CreateCommandErrorResponse(mtest.CommandError{Code: 96, Message: "failed"}))

		state, err := mongo.MongoGetRelationState(ctx, 10, 20)
		assert.Equal(mt, 0, state)
		test.AssertDatabaseError_Mongo(mt, err)
		appErr, ok := numan_error.AsAppError(err)
		require.True(mt, ok)
		_, nestedAppErr := numan_error.AsAppError(appErr.Unwrap())
		assert.False(mt, nestedAppErr, "AppError from Collection.GetPaginated must not be double-wrapped")
	})

	// 3. Not found
	mt.Run("Not found", func(mt *mtest.T) {
		mongo.Relations = test.NewMockCollection(mt, "relations", nil)
		mt.AddMockResponses(mtest.CreateCursorResponse(0, "test.relations", mtest.FirstBatch))

		state, err := mongo.MongoGetRelationState(ctx, 10, 20)
		assert.Equal(mt, 0, state)
		test.AssertNotFoundError_Mongo(mt, err, numan_error.CodeNotFound)
	})

	// 4. Invalid state format
	mt.Run("Invalid state format", func(mt *mtest.T) {
		mongo.Relations = test.NewMockCollection(mt, "relations", nil)
		mt.AddMockResponses(mtest.CreateCursorResponse(0, "test.relations", mtest.FirstBatch, bson.D{
			{Key: "state", Value: "invalid_string_state"},
		}))

		state, err := mongo.MongoGetRelationState(ctx, 10, 20)
		assert.Equal(mt, 0, state)
		test.AssertDatabaseError_Mongo(mt, err)
	})

	// 5. Success with various state types
	tests := []struct {
		name     string
		val      any
		expected int
	}{
		{"float64", float64(1), 1},
		{"int32", int32(2), 2},
		{"int64", int64(3), 3},
		{"int", int(4), 4},
	}

	for _, tc := range tests {
		mt.Run("Success "+tc.name, func(mt *mtest.T) {
			mongo.Relations = test.NewMockCollection(mt, "relations", nil)
			mt.AddMockResponses(mtest.CreateCursorResponse(0, "test.relations", mtest.FirstBatch, bson.D{
				{Key: "state", Value: tc.val},
			}))

			state, err := mongo.MongoGetRelationState(ctx, 10, 20)
			require.NoError(mt, err)
			assert.Equal(mt, tc.expected, state)
		})
	}
}

func TestMongoGetRelationStatesBatch(t *testing.T) {
	defer test.ResetCollections()

	ctx := context.Background()

	// 1. mongo.Relations is nil
	mongo.Relations = nil
	_, err := mongo.MongoGetRelationStatesBatch(ctx, 10, []int64{20, 30})
	test.AssertDatabaseError_Mongo(t, err)

	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))

	// 2. Empty targetIDs returns empty map without hitting Mongo
	mt.Run("Empty targetIDs", func(mt *mtest.T) {
		mongo.Relations = test.NewMockCollection(mt, "relations", nil)
		got, err := mongo.MongoGetRelationStatesBatch(ctx, 10, nil)
		require.NoError(mt, err)
		assert.Empty(mt, got)
	})

	// 3. Batch success with secondary_id (canonical) and target_id (legacy fallback) + verifies filter uses primary_id/secondary_id
	mt.Run("Success canonical and legacy fields", func(mt *mtest.T) {
		mongo.Relations = test.NewMockCollection(mt, "relations", nil)
		mt.AddMockResponses(mtest.CreateCursorResponse(0, "test.relations", mtest.FirstBatch,
			bson.D{{Key: "secondary_id", Value: int64(20)}, {Key: "state", Value: int32(1)}},
			bson.D{{Key: "target_id", Value: int64(30)}, {Key: "state", Value: int64(2)}},
		))

		got, err := mongo.MongoGetRelationStatesBatch(ctx, 10, []int64{20, 30})
		require.NoError(mt, err)
		assert.Equal(mt, map[int64]int{20: 1, 30: 2}, got)

		evt := mt.GetStartedEvent()
		require.NotNil(mt, evt)
		filterRaw := evt.Command.Lookup("filter")
		assert.Equal(mt, int64(10), filterRaw.Document().Lookup("primary_id").Int64())
		assert.NotZero(mt, filterRaw.Document().Lookup("secondary_id").Type)
	})

	// 4. DB error
	mt.Run("DB error", func(mt *mtest.T) {
		mongo.Relations = test.NewMockCollection(mt, "relations", nil)
		mt.AddMockResponses(mtest.CreateCommandErrorResponse(mtest.CommandError{Code: 96, Message: "failed"}))

		_, err := mongo.MongoGetRelationStatesBatch(ctx, 10, []int64{20})
		test.AssertDatabaseError_Mongo(mt, err)
	})

	// 5. Invalid state type
	mt.Run("Invalid state format", func(mt *mtest.T) {
		mongo.Relations = test.NewMockCollection(mt, "relations", nil)
		mt.AddMockResponses(mtest.CreateCursorResponse(0, "test.relations", mtest.FirstBatch,
			bson.D{{Key: "secondary_id", Value: int64(20)}, {Key: "state", Value: "bad"}},
		))

		_, err := mongo.MongoGetRelationStatesBatch(ctx, 10, []int64{20})
		test.AssertDatabaseError_Mongo(mt, err)
	})
}
