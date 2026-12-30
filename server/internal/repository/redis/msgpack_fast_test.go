package redis_test

import (
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/badge_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/message_models"
	repoRedis "github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vmihailenco/msgpack/v5"
)

func TestDecodeMessagePayloadFast(t *testing.T) {
	t.Run("text_message_zero_alloc_exact_match", func(t *testing.T) {
		orig := message_models.MessagePayload{
			ID:                900123456789,
			ConversationID:    70001,
			SenderID:          1042,
			MessageType:       0,
			Content:           "Message de stress #42 avec émojis 🚀❤️ et unicode éàù",
			CreatedAt:         1766699999123,
			UpdatedAt:         1766700000456,
			Visibility:        true,
			AllowNewReactions: true,
		}
		rawBytes, err := msgpack.Marshal(&orig)
		require.NoError(t, err)
		raw := string(rawBytes)

		var fast message_models.MessagePayload
		require.NoError(t, repoRedis.DecodeMessagePayloadFast(raw, &fast))
		assert.Equal(t, orig, fast)

		allocs := testing.AllocsPerRun(100, func() {
			_ = repoRedis.DecodeMessagePayloadFast(raw, &fast)
		})
		assert.Zero(t, allocs, "DecodeMessagePayloadFast must perform 0 allocations on plain text messages")
	})

	t.Run("soft_deleted_and_gdpr_sender_zero", func(t *testing.T) {
		orig := message_models.MessagePayload{
			ID:                900001,
			ConversationID:    70001,
			SenderID:          0,
			MessageType:       0,
			Content:           "",
			CreatedAt:         1000,
			UpdatedAt:         2000,
			Visibility:        false,
			AllowNewReactions: false,
		}
		rawBytes, err := msgpack.Marshal(&orig)
		require.NoError(t, err)

		var fast message_models.MessagePayload
		require.NoError(t, repoRedis.DecodeMessagePayloadFast(string(rawBytes), &fast))
		assert.Equal(t, orig, fast)
	})

	t.Run("message_with_attachments_falls_back_losslessly", func(t *testing.T) {
		orig := message_models.MessagePayload{
			ID:             900099,
			ConversationID: 70001,
			SenderID:       1001,
			MessageType:    1,
			Content:        "Photo!",
			Attachments: map[string]any{
				"media_id": int64(500001),
				"caption":  "Alpes",
			},
			CreatedAt:         1766699999000,
			UpdatedAt:         1766699999500,
			Visibility:        true,
			AllowNewReactions: true,
		}
		rawBytes, err := msgpack.Marshal(&orig)
		require.NoError(t, err)

		var ref, fast message_models.MessagePayload
		require.NoError(t, repoRedis.UnmarshalMsgPackString(string(rawBytes), &ref))
		require.NoError(t, repoRedis.DecodeMessagePayloadFast(string(rawBytes), &fast))
		assert.Equal(t, ref, fast)
	})

	t.Run("DecodeUserIdentityFast_zero_alloc_exact_match", func(t *testing.T) {
		user := lite_models.UserLiteRequest{
			ID:                      1042,
			Username:                "user_certified_1042",
			FirstName:               "Alice",
			LastName:                "Dupont",
			ProfilePictureID:        300042,
			Bio:                     "Passionné de tech #golang #perf",
			Grade:                   2,
			TrustScore:              0.94,
			ModeratorTrustScore:     0.88,
			BlameCount:              1,
			QuarantinePostsApproved: 12,
			Badges: lite_models.UserBadges{
				"certified": badge_models.BadgeMetadata{IssuedAt: time.Unix(1700000000, 0).UTC(), CertHash: "abc123"},
				"founder":   badge_models.BadgeMetadata{IssuedAt: time.Unix(1700000100, 0).UTC()},
			},
			ConversationPermission: 1,
			AddGroupPermission:     2,
			HideConnections:        0,
			ShowOnlineStatus:       true,
			AllowTagging:           1,
			AllowMentions:          1,
		}
		rawBytes, err := msgpack.Marshal(&user)
		require.NoError(t, err)
		raw := string(rawBytes)

		var ident repoRedis.UserIdentityFast
		require.NoError(t, repoRedis.DecodeUserIdentityFast(raw, &ident))
		assert.Equal(t, user.ID, ident.ID)
		assert.Equal(t, user.Username, ident.Username)
		assert.Equal(t, user.ProfilePictureID, ident.ProfilePictureID)

		allocs := testing.AllocsPerRun(100, func() {
			_ = repoRedis.DecodeUserIdentityFast(raw, &ident)
		})
		assert.Zero(t, allocs, "DecodeUserIdentityFast must perform 0 allocations")
	})
}
