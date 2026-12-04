package mongo

import (
	"context"
	"net/http"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	infraMongo "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/mongo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo/integration/mtest"
)

func TestMongoSchedulerMaintenance_NilClientSafe(t *testing.T) {
	orig := infraMongo.MongoClient
	infraMongo.MongoClient = nil
	t.Cleanup(func() { infraMongo.MongoClient = orig })

	deleted, err := FuncPurgeOldSoftDeletes(context.Background(), 1000, []string{"posts", "comments"})
	require.NoError(t, err)
	assert.Equal(t, int64(0), deleted)

	stats, err := FuncAuditCollectionStats(context.Background(), []string{"posts", "comments"})
	require.NoError(t, err)
	assert.Empty(t, stats)

	assert.False(t, FuncIsSecondaryNode(context.Background()))
	require.NoError(t, FuncCompactCollectionIfSecondary(context.Background(), "posts"))
}

func TestMongoSchedulerMaintenance_ErrorHandling(t *testing.T) {
	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))

	mt.Run("FuncAuditCollectionStats skips failing collection", func(mt *mtest.T) {
		orig := infraMongo.MongoClient
		infraMongo.MongoClient = mt.Client
		t.Cleanup(func() { infraMongo.MongoClient = orig })

		mt.AddMockResponses(
			mtest.CreateCommandErrorResponse(mtest.CommandError{Code: 26, Message: "ns not found"}),
			mtest.CreateSuccessResponse(
				bson.E{Key: "size", Value: int64(512)},
				bson.E{Key: "storageSize", Value: int64(1024)},
				bson.E{Key: "count", Value: int64(4)},
			),
		)

		stats, err := FuncAuditCollectionStats(context.Background(), []string{"missing", "posts"})
		require.NoError(mt, err)
		require.Len(mt, stats, 1)
		assert.Equal(mt, "posts", stats[0].Collection)
		assert.Equal(mt, int64(4), stats[0].Count)
	})

	mt.Run("FuncIsSecondaryNode returns false on hello command error", func(mt *mtest.T) {
		orig := infraMongo.MongoClient
		infraMongo.MongoClient = mt.Client
		t.Cleanup(func() { infraMongo.MongoClient = orig })

		mt.AddMockResponses(mtest.CreateCommandErrorResponse(mtest.CommandError{Code: 96, Message: "hello failed"}))
		assert.False(mt, FuncIsSecondaryNode(context.Background()))
	})

	mt.Run("FuncCompactCollectionIfSecondary wraps compact command error in AppError", func(mt *mtest.T) {
		orig := infraMongo.MongoClient
		infraMongo.MongoClient = mt.Client
		t.Cleanup(func() { infraMongo.MongoClient = orig })

		mt.AddMockResponses(
			mtest.CreateSuccessResponse(bson.E{Key: "secondary", Value: true}),
			mtest.CreateCommandErrorResponse(mtest.CommandError{Code: 96, Message: "compact failed"}),
		)

		err := FuncCompactCollectionIfSecondary(context.Background(), "posts")
		require.Error(mt, err)
		appErr, ok := numan_error.AsAppError(err)
		require.True(mt, ok)
		assert.Equal(mt, http.StatusInternalServerError, appErr.HTTPStatus)
		assert.Equal(mt, numan_error.CodeDatabaseError, appErr.Code)
		assert.NotNil(mt, appErr.Unwrap())
	})

	mt.Run("FuncPurgeOldSoftDeletes uses real collection schemas for comments and messages", func(mt *mtest.T) {
		orig := infraMongo.MongoClient
		infraMongo.MongoClient = mt.Client
		t.Cleanup(func() { infraMongo.MongoClient = orig })

		mt.AddMockResponses(
			mtest.CreateSuccessResponse(bson.E{Key: "n", Value: int32(3)}),
			mtest.CreateSuccessResponse(bson.E{Key: "n", Value: int32(2)}),
			mtest.CreateSuccessResponse(bson.E{Key: "n", Value: int32(5)}),
		)

		cutoffs := map[string]int64{
			"content.posts":      1700000000000,
			"content.comments":   1700000001000,
			"messaging.messages": 1700000002000,
		}
		deleted, err := FuncPurgeOldSoftDeletesByCollection(
			context.Background(),
			[]string{"content.posts", "content.comments", "messaging.messages"},
			cutoffs,
			1700000000000,
		)
		require.NoError(mt, err)
		assert.Equal(mt, int64(10), deleted)

		msgFilter := buildSoftDeletePurgeFilter("messaging.messages", 1700000002000)
		assert.Equal(mt, false, msgFilter["visibility"])

		commentFilter := buildSoftDeletePurgeFilter("content.comments", 1700000001000)
		assert.Equal(mt, -1, commentFilter["visibility"])
		assert.NotNil(mt, commentFilter["$or"], "content.comments filter must handle DateTime, int64, and RFC3339 updated_at")
	})
}
