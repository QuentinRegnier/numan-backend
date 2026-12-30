package mongo

import (
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/saved_models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/bson"
)

func TestDecodeSavedPayloadFast(t *testing.T) {
	t.Run("decodes_valid_int64_and_int32_fields", func(t *testing.T) {
		raw, err := bson.Marshal(bson.D{
			{Key: "id", Value: int64(900001)},
			{Key: "user_id", Value: int32(1001)},
			{Key: "post_id", Value: int64(50001)},
			{Key: "created_at", Value: int64(1735000000000)},
			{Key: "extra_ignored", Value: "ignored"},
		})
		require.NoError(t, err)

		var out saved_models.SavedPayload
		require.NoError(t, decodeSavedPayloadFast(bson.Raw(raw), &out))
		assert.Equal(t, int64(900001), out.ID)
		assert.Equal(t, int64(1001), out.UserID)
		assert.Equal(t, int64(50001), out.PostID)
		assert.Equal(t, int64(1735000000000), out.CreatedAt)
	})

	t.Run("falls_back_and_errors_on_invalid_field_type", func(t *testing.T) {
		raw, err := bson.Marshal(bson.D{
			{Key: "id", Value: "invalid_id_not_int64"},
		})
		require.NoError(t, err)

		var out saved_models.SavedPayload
		err = decodeSavedPayloadFast(bson.Raw(raw), &out)
		assert.Error(t, err)
	})
}
