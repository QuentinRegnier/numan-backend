package mongo

import (
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/notification_models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
)

func TestDecodeNotificationPayloadFast(t *testing.T) {
	t.Run("full document with extra _id field", func(t *testing.T) {
		raw, err := bson.Marshal(bson.D{
			{Key: "_id", Value: primitive.NewObjectID()},
			{Key: "id", Value: int64(200001)},
			{Key: "user_id", Value: int64(1001)},
			{Key: "actor_id", Value: int64(1002)},
			{Key: "type", Value: "post_like"},
			{Key: "target_id", Value: int64(50001)},
			{Key: "is_read", Value: true},
			{Key: "created_at", Value: int64(1700000000000)},
		})
		require.NoError(t, err)

		var got notification_models.NotificationPayload
		require.NoError(t, decodeNotificationPayloadFast(raw, &got))
		assert.Equal(t, notification_models.NotificationPayload{
			ID:        200001,
			UserID:    1001,
			ActorID:   1002,
			Type:      "post_like",
			TargetID:  50001,
			IsRead:    true,
			CreatedAt: 1700000000000,
		}, got)
	})

	t.Run("int32 numeric fields and null values", func(t *testing.T) {
		raw, err := bson.Marshal(bson.D{
			{Key: "id", Value: int32(42)},
			{Key: "user_id", Value: int32(7)},
			{Key: "actor_id", Value: int32(8)},
			{Key: "type", Value: nil},
			{Key: "target_id", Value: nil},
			{Key: "is_read", Value: false},
			{Key: "created_at", Value: int64(12345)},
		})
		require.NoError(t, err)

		var got notification_models.NotificationPayload
		require.NoError(t, decodeNotificationPayloadFast(raw, &got))
		assert.Equal(t, notification_models.NotificationPayload{
			ID:        42,
			UserID:    7,
			ActorID:   8,
			Type:      "",
			TargetID:  0,
			IsRead:    false,
			CreatedAt: 12345,
		}, got)
	})

	t.Run("malformed field falls back to bson.Unmarshal and returns error", func(t *testing.T) {
		raw, err := bson.Marshal(bson.D{
			{Key: "id", Value: "invalid_id"},
		})
		require.NoError(t, err)

		var got notification_models.NotificationPayload
		err = decodeNotificationPayloadFast(raw, &got)
		assert.Error(t, err)
	})
}
