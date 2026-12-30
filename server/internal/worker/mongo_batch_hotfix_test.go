package worker

import (
	"context"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/post_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/mongo"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo/integration/mtest"
)

func TestFlushMongo_PostDeleteCascadesToMediaCollection(t *testing.T) {
	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))

	mt.Run("deletes linked media from content.media and only soft-deletes post in content.posts", func(mt *mtest.T) {
		origPosts, origComments, origLikes, origSaved, origMedia := mongo.Posts, mongo.Comments, mongo.Likes, mongo.Saved, mongo.Media
		t.Cleanup(func() {
			mongo.Posts = origPosts
			mongo.Comments = origComments
			mongo.Likes = origLikes
			mongo.Saved = origSaved
			mongo.Media = origMedia
		})

		mongo.Posts = &mongo.Collection{Name: "content.posts", DB: mt.DB}
		mongo.Comments = &mongo.Collection{Name: "content.comments", DB: mt.DB}
		mongo.Likes = &mongo.Collection{Name: "content.likes", DB: mt.DB}
		mongo.Saved = &mongo.Collection{Name: "content.saved", DB: mt.DB}
		mongo.Media = &mongo.Collection{Name: "content.media", DB: mt.DB}

		// Responses: comments DeleteMany, likes DeleteMany, saved DeleteMany, media DeleteMany, posts BulkWrite (update)
		mt.AddMockResponses(
			mtest.CreateSuccessResponse(bson.E{Key: "n", Value: int32(1)}),
			mtest.CreateSuccessResponse(bson.E{Key: "n", Value: int32(2)}),
			mtest.CreateSuccessResponse(bson.E{Key: "n", Value: int32(1)}),
			mtest.CreateSuccessResponse(bson.E{Key: "n", Value: int32(2)}),
			mtest.CreateSuccessResponse(bson.E{Key: "n", Value: int32(1)}),
		)

		flushMongo(context.Background(), []redis.AsyncEvent{
			{
				ID:     1001,
				Type:   redis.EntityPost,
				Action: redis.ActionDelete,
				Payload: post_models.PostPayload{
					ID:       1001,
					UserID:   42,
					MediaIDs: []int64{9001, 9002},
				},
			},
		})

		events := mt.GetAllStartedEvents()
		var mediaDeleted bool
		var postsHardDeleted bool
		var postsSoftUpdated bool

		for _, evt := range events {
			if evt.CommandName == "delete" {
				target := evt.Command.Lookup("delete").StringValue()
				if target == "content.media" {
					mediaDeleted = true
				}
				if target == "content.posts" {
					postsHardDeleted = true
				}
			}
			if evt.CommandName == "update" {
				target := evt.Command.Lookup("update").StringValue()
				if target == "content.posts" {
					postsSoftUpdated = true
					assert.Contains(mt, evt.Command.String(), "updated_at")
				}
			}
		}

		require.True(mt, mediaDeleted, "linked media must be deleted from content.media")
		assert.False(mt, postsHardDeleted, "ActionDelete on post must NOT append a DeleteManyModel onto content.posts")
		assert.True(mt, postsSoftUpdated, "ActionDelete on post must soft-delete content.posts with updated_at")
	})
}

func TestFlushMongo_NegativeCommentCountDeltaClampedToZero(t *testing.T) {
	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))

	mt.Run("negative comment_count delta uses $max pipeline clamp instead of raw $inc", func(mt *mtest.T) {
		origPosts, origComments := mongo.Posts, mongo.Comments
		t.Cleanup(func() {
			mongo.Posts = origPosts
			mongo.Comments = origComments
		})

		mongo.Posts = &mongo.Collection{Name: "content.posts", DB: mt.DB}
		mongo.Comments = &mongo.Collection{Name: "content.comments", DB: mt.DB}

		// Responses: comments DeleteOne + posts BulkWrite (pipeline clamp update)
		mt.AddMockResponses(
			mtest.CreateSuccessResponse(bson.E{Key: "n", Value: int32(1)}),
			mtest.CreateSuccessResponse(bson.E{Key: "n", Value: int32(1)}),
		)

		flushMongo(context.Background(), []redis.AsyncEvent{
			{
				ID:     5001,
				Type:   redis.EntityComment,
				Action: redis.ActionDelete,
				Payload: map[string]any{
					"id":      float64(5001),
					"post_id": float64(1001),
					"user_id": float64(42),
				},
			},
		})

		var foundClampedUpdate bool
		for _, evt := range mt.GetAllStartedEvents() {
			if evt.CommandName == "update" && evt.Command.Lookup("update").StringValue() == "content.posts" {
				cmdStr := evt.Command.String()
				if assert.Contains(mt, cmdStr, "$max") && assert.Contains(mt, cmdStr, "comment_count") {
					foundClampedUpdate = true
				}
			}
		}
		require.True(mt, foundClampedUpdate, "negative comment_count delta must be clamped at 0 via $max")
	})
}

func TestPurifyBatch_PreservesActionDelete(t *testing.T) {
	events := []redis.AsyncEvent{
		{
			ID:     5001,
			Type:   redis.EntityComment,
			Action: redis.ActionDelete,
			Payload: map[string]any{
				"id":      float64(5001),
				"post_id": float64(1001),
				"user_id": float64(42),
			},
		},
	}
	res := purifyBatch(context.Background(), events)
	require.Len(t, res, 1)
	assert.Equal(t, int64(5001), res[0].ID)
	assert.Equal(t, redis.ActionDelete, res[0].Action)
}
