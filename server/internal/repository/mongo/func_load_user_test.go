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

func TestMongoLoadUser(t *testing.T) {
	defer test.ResetCollections()

	ctx := context.Background()

	// 1. mongo.Users is nil
	mongo.Users = nil
	u, err := mongo.MongoLoadUser(ctx, 10, "", "", "")
	assert.Empty(t, u.ID)
	test.AssertDatabaseError_Mongo(t, err)

	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))

	// 2. No search criteria provided
	mt.Run("No search criteria provided", func(mt *mtest.T) {
		mongo.Users = test.NewMockCollection(mt, "users", nil)
		u, err := mongo.MongoLoadUser(ctx, -1, "", "", "")
		assert.Empty(mt, u.ID)
		test.AssertDatabaseError_Mongo(mt, err)
	})

	// 3. DB error
	mt.Run("DB error", func(mt *mtest.T) {
		mongo.Users = test.NewMockCollection(mt, "users", nil)
		mt.AddMockResponses(mtest.CreateCommandErrorResponse(mtest.CommandError{Code: 96, Message: "failed"}))

		u, err := mongo.MongoLoadUser(ctx, 10, "", "", "")
		assert.Empty(mt, u.ID)
		test.AssertDatabaseError_Mongo(mt, err)
	})

	// 4. Not found
	mt.Run("Not found", func(mt *mtest.T) {
		mongo.Users = test.NewMockCollection(mt, "users", nil)
		mt.AddMockResponses(mtest.CreateCursorResponse(0, "test.users", mtest.FirstBatch))

		u, err := mongo.MongoLoadUser(ctx, 10, "", "", "")
		assert.Empty(mt, u.ID)
		test.AssertNotFoundError_Mongo(mt, err, numan_error.CodeNotFound)
	})

	// 5. Deserialization error
	mt.Run("Deserialization error", func(mt *mtest.T) {
		mongo.Users = test.NewMockCollection(mt, "users", nil)
		mt.AddMockResponses(mtest.CreateCursorResponse(0, "test.users", mtest.FirstBatch, bson.D{
			{Key: "id", Value: "invalid_id_not_int64"},
		}))

		u, err := mongo.MongoLoadUser(ctx, 10, "", "", "")
		assert.Empty(mt, u.ID)
		test.AssertDatabaseError_Mongo(mt, err)
	})

	// 6. Success
	mt.Run("Success with ID", func(mt *mtest.T) {
		mongo.Users = test.NewMockCollection(mt, "users", nil)
		mt.AddMockResponses(mtest.CreateCursorResponse(0, "test.users", mtest.FirstBatch, bson.D{
			{Key: "id", Value: int64(10)},
			{Key: "username", Value: "alice"},
			{Key: "email", Value: "alice@example.com"},
		}))

		u, err := mongo.MongoLoadUser(ctx, 10, "", "", "")
		require.NoError(mt, err)
		assert.Equal(mt, int64(10), u.ID)
		assert.Equal(mt, "alice", u.Username)
	})

	mt.Run("Success with Email", func(mt *mtest.T) {
		mongo.Users = test.NewMockCollection(mt, "users", nil)
		mt.AddMockResponses(mtest.CreateCursorResponse(0, "test.users", mtest.FirstBatch, bson.D{
			{Key: "id", Value: int64(20)},
			{Key: "username", Value: "bob"},
			{Key: "email", Value: "bob@example.com"},
		}))

		u, err := mongo.MongoLoadUser(ctx, -1, "", "bob@example.com", "")
		require.NoError(mt, err)
		assert.Equal(mt, int64(20), u.ID)
		assert.Equal(mt, "bob", u.Username)
	})
}
