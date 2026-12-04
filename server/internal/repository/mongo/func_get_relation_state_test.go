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
