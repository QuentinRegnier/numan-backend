package mongo

import (
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/badge_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/comment_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/media_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/message_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/post_models"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/bson"
)

func TestBSONFastDecodeParity(t *testing.T) {
	t.Run("PostPayload populated and empty slices", func(t *testing.T) {
		orig := post_models.PostPayload{
			ID:                123456,
			UserID:            99,
			Content:           "Hello Numan 🚀",
			Hashtags:          []string{"go", "perf"},
			IndirectHashtags:  []string{},
			Identifiers:       []int64{10, 20},
			MediaIDs:          []int64{500001},
			Visibility:        1,
			PriorityLevel:     2,
			Location:          "Paris",
			LikeCount:         42,
			CommentCount:      5,
			ViewCount:         1000,
			RepostCount:       7,
			ReportCount:       0,
			HasMedia:          true,
			IAScoreMax:        0.125,
			Vector:            []float32{0.5, -0.25, 1.0},
			VectorVersion:     3,
			Lang:              1,
			TelemetryDwellSum: 12.5,
			TelemetryDwellSq:  156.25,
			TelemetryClicks:   4,
			CreatedAt:         1700000000000,
			UpdatedAt:         1700000005000,
		}
		raw, err := bson.Marshal(orig)
		require.NoError(t, err)

		var expected, got post_models.PostPayload
		require.NoError(t, bson.Unmarshal(raw, &expected))
		require.NoError(t, decodePostPayloadFast(raw, &got))
		require.Equal(t, expected, got)
	})

	t.Run("UserLiteRawDoc with badges", func(t *testing.T) {
		orig := UserLiteRawDoc{
			ID:                      42,
			Username:                "alice",
			FirstName:               "Alice",
			LastName:                "Dupont",
			ProfilePictureID:        300042,
			Bio:                     "Bio test",
			Grade:                   2,
			TrustScore:              0.88,
			ModeratorTrustScore:     0.95,
			BlameCount:              1,
			QuarantinePostsApproved: 3,
			Badges:                  lite_models.UserBadges{"verified": badge_models.BadgeMetadata{CertHash: "abc123"}},
			Desactivated:            false,
			Banned:                  false,
		}
		raw, err := bson.Marshal(orig)
		require.NoError(t, err)

		var expected, got UserLiteRawDoc
		require.NoError(t, bson.Unmarshal(raw, &expected))
		require.NoError(t, decodeUserLiteRawFast(raw, &got))
		require.Equal(t, expected, got)
	})

	t.Run("MessageReactionPayload", func(t *testing.T) {
		orig := message_models.MessageReactionPayload{
			ID:        777,
			MessageID: 888,
			UserID:    999,
			Reaction:  "🔥",
			CreatedAt: 1700000000123,
		}
		raw, err := bson.Marshal(orig)
		require.NoError(t, err)

		var expected, got message_models.MessageReactionPayload
		require.NoError(t, bson.Unmarshal(raw, &expected))
		require.NoError(t, decodeMessageReactionFast(raw, &got))
		require.Equal(t, expected, got)
	})

	t.Run("MediaPayload", func(t *testing.T) {
		orig := media_models.MediaPayload{
			ID:          500001,
			OwnerID:     42,
			BlobID:      9001,
			StoragePath: "uploads/test.webp",
			Visibility:  1,
			IAScore:     0.03,
			CreatedAt:   1700000000000,
			UpdatedAt:   1700000000999,
		}
		raw, err := bson.Marshal(orig)
		require.NoError(t, err)

		var expected, got media_models.MediaPayload
		require.NoError(t, bson.Unmarshal(raw, &expected))
		require.NoError(t, decodeMediaPayloadFast(raw, &got))
		require.Equal(t, expected, got)
	})

	t.Run("CommentPayload", func(t *testing.T) {
		repostID := int64(4242)
		orig := comment_models.CommentPayload{
			ID:          99001,
			PostID:      55001,
			UserID:      1001,
			Content:     "Super commentaire !",
			Visibility:  0,
			LikeCount:   12,
			Score:       24,
			ViaRepostID: &repostID,
			CreatedAt:   "2026-01-01T12:00:00Z",
			UpdatedAt:   "2026-01-01T12:05:00Z",
		}
		raw, err := bson.Marshal(orig)
		require.NoError(t, err)

		var expected, got comment_models.CommentPayload
		require.NoError(t, bson.Unmarshal(raw, &expected))
		require.NoError(t, decodeCommentPayloadFast(raw, &got))
		require.Equal(t, expected, got)
	})
}
