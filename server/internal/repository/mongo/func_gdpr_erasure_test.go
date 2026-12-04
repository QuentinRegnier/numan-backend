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

func TestFuncPurgeUserFromAllL2Collections(t *testing.T) {
	defer test.ResetCollections()

	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))

	mt.Run("invalid userID returns 0 cleanly", func(mt *mtest.T) {
		n, err := mongo.FuncPurgeUserFromAllL2Collections(context.Background(), 0)
		require.NoError(mt, err)
		assert.Equal(mt, int64(0), n)
	})

	mt.Run("purges all 14 DeleteMany collections and dissociates Messages sender_id=0", func(mt *mtest.T) {
		mongo.Users = test.NewMockCollection(mt, "users", nil)
		mongo.UserSettings = test.NewMockCollection(mt, "user_settings", nil)
		mongo.Sessions = test.NewMockCollection(mt, "sessions", nil)
		mongo.Relations = test.NewMockCollection(mt, "relations", nil)
		mongo.Passkeys = test.NewMockCollection(mt, "user_passkeys", nil)
		mongo.Posts = test.NewMockCollection(mt, "posts", nil)
		mongo.Comments = test.NewMockCollection(mt, "comments", nil)
		mongo.Likes = test.NewMockCollection(mt, "likes", nil)
		mongo.Media = test.NewMockCollection(mt, "media", nil)
		mongo.Saved = test.NewMockCollection(mt, "saved", nil)
		mongo.Members = test.NewMockCollection(mt, "members", nil)
		mongo.MessageReactions = test.NewMockCollection(mt, "message_reactions", nil)
		mongo.Messages = test.NewMockCollection(mt, "messages", nil)
		mongo.Notifications = test.NewMockCollection(mt, "notifications", nil)
		mongo.UserRecoSkips = test.NewMockCollection(mt, "user_reco_skips", nil)

		// 12 DeleteMany before Messages + 1 UpdateMany for Messages + 2 DeleteMany after = 15 responses
		responses := make([]bson.D, 0, 15)
		for i := 0; i < 12; i++ {
			responses = append(responses, mtest.CreateSuccessResponse(bson.E{Key: "n", Value: int32(1)}))
		}
		// UpdateMany response for messaging.messages
		responses = append(responses, mtest.CreateSuccessResponse(
			bson.E{Key: "n", Value: int32(3)},
			bson.E{Key: "nModified", Value: int32(3)},
		))
		for i := 0; i < 2; i++ {
			responses = append(responses, mtest.CreateSuccessResponse(bson.E{Key: "n", Value: int32(2)}))
		}
		mt.AddMockResponses(responses...)

		total, err := mongo.FuncPurgeUserFromAllL2Collections(context.Background(), 42)
		require.NoError(mt, err)
		// 12*1 + 3 + 2*2 = 19
		assert.Equal(mt, int64(19), total)
	})
}
