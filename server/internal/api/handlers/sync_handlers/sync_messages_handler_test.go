package sync_handlers_test

import (
	"context"
	"database/sql/driver"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/conversation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/member_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/message_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/sync_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	repoRedis "github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSyncMessagesHandler(t *testing.T) {
	t.Run("200_returns_empty_deltas_for_valid_member", func(t *testing.T) {
		_ = test.SetupTestRedis(t)
		ctx := context.Background()
		require.NoError(t, object_cache_service.SetConversationInObjectCache(ctx, conversation_models.ConversationPayload{
			ID: 8001, Type: variables.ConversationTypeGroup,
		}))
		require.NoError(t, object_cache_service.SetMemberInObjectCache(ctx, member_models.MemberPayload{
			ID: 1, ConversationID: 8001, UserID: 42, Role: variables.MemberRoleNormal,
		}))

		r := setupSyncRouter(int64(42))
		w := performSyncRequest(r, "/sync/messages", map[string]any{
			"conversation_id": 8001,
			"since_ms":        0,
		})
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

		var out sync_models.SyncMessagesOutput
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		assert.NotNil(t, out.Messages)
	})

	t.Run("403_non_member_is_forbidden", func(t *testing.T) {
		_ = test.SetupTestRedis(t)
		ctx := context.Background()
		require.NoError(t, object_cache_service.SetConversationInObjectCache(ctx, conversation_models.ConversationPayload{
			ID: 8001, Type: variables.ConversationTypeGroup,
		}))
		_, dbCleanup := test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return test.NewMockRows([]string{"id"}, nil), nil
		}, nil)
		t.Cleanup(dbCleanup)

		r := setupSyncRouter(int64(999))
		w := performSyncRequest(r, "/sync/messages", map[string]any{
			"conversation_id": 8001,
			"since_ms":        0,
		})
		require.True(t, w.Code == http.StatusForbidden || w.Code == http.StatusNotFound, "got %d: %s", w.Code, w.Body.String())
	})

	t.Run("400_missing_conversation_id", func(t *testing.T) {
		_ = test.SetupTestRedis(t)
		r := setupSyncRouter(int64(42))
		w := performSyncRequest(r, "/sync/messages", map[string]any{"since_ms": 0})
		require.Equal(t, http.StatusBadRequest, w.Code)
	})

	t.Run("200_hydrates_community_messages_reactions_soft_deletes_and_exact_json_contract", func(t *testing.T) {
		_ = test.SetupTestRedis(t)
		ctx := context.Background()

		require.NoError(t, object_cache_service.SetConversationInObjectCache(ctx, conversation_models.ConversationPayload{
			ID: 8002, Type: variables.ConversationTypeCommunityPub,
		}))
		require.NoError(t, object_cache_service.SetMemberInObjectCache(ctx, member_models.MemberPayload{
			ID: 2, ConversationID: 8002, UserID: 42, Role: variables.MemberRoleOwner,
		}))
		require.NoError(t, cache_service.UpdateUserLiteInSpeedCache(ctx, lite_models.UserLiteRequest{
			ID: 101, Username: "alice_sync", ProfilePictureID: 300101,
		}))
		require.NoError(t, cache_service.UpdateUserLiteInSpeedCache(ctx, lite_models.UserLiteRequest{
			ID: 102, Username: "bob_sync", ProfilePictureID: 300102,
		}))

		m1 := message_models.MessagePayload{
			ID:                91001,
			ConversationID:    8002,
			SenderID:          101,
			MessageType:       variables.MessageTypeText,
			Content:           "Hello <world> & \"friends\"\nLine2 🚀",
			CreatedAt:         1000,
			UpdatedAt:         1500,
			Visibility:        true,
			AllowNewReactions: true,
		}
		m2 := message_models.MessagePayload{
			ID:                91002,
			ConversationID:    8002,
			SenderID:          0, // RGPD deleted_user
			MessageType:       variables.MessageTypeText,
			Content:           "",
			CreatedAt:         2000,
			UpdatedAt:         2500,
			Visibility:        false, // Soft-deleted message must be preserved for client SQLite purge
			AllowNewReactions: false,
		}
		m3 := message_models.MessagePayload{
			ID:                91003,
			ConversationID:    8002,
			SenderID:          102,
			MessageType:       variables.MessageTypeText,
			Content:           "Multi reactions",
			CreatedAt:         3000,
			UpdatedAt:         3500,
			Visibility:        true,
			AllowNewReactions: true,
		}
		require.NoError(t, object_cache_service.SetMessageInObjectCache(ctx, m1))
		require.NoError(t, object_cache_service.SetMessageInObjectCache(ctx, m2))
		require.NoError(t, object_cache_service.SetMessageInObjectCache(ctx, m3))

		require.NoError(t, repoRedis.ConvMessageLedger.ZAdd(ctx, 8002, 1500, "91001"))
		require.NoError(t, repoRedis.ConvMessageLedger.ZAdd(ctx, 8002, 2500, "91002"))
		require.NoError(t, repoRedis.ConvMessageLedger.ZAdd(ctx, 8002, 3500, "91003"))

		require.NoError(t, cache_service.IncrementReactionCount(ctx, m1.ID, "❤️", 2))
		require.NoError(t, cache_service.SetUserReaction(ctx, m1.ID, 42, "❤️"))
		require.NoError(t, cache_service.IncrementReactionCount(ctx, m3.ID, "🔥", 3))
		require.NoError(t, cache_service.IncrementReactionCount(ctx, m3.ID, "👍", 1))

		r := setupSyncRouter(int64(42))
		w := performSyncRequest(r, "/sync/messages", map[string]any{
			"conversation_id": 8002,
			"since_ms":        0,
		})
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

		var out sync_models.SyncMessagesOutput
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		require.Len(t, out.Messages, 3)

		assert.Equal(t, int64(91001), out.Messages[0].ID)
		assert.Equal(t, "alice_sync", out.Messages[0].SenderUsername)
		assert.Equal(t, int64(300101), out.Messages[0].SenderAvatarCommunityID)
		assert.Equal(t, map[string]int{"❤️": 2}, out.Messages[0].ReactionCounts)
		assert.Equal(t, "❤️", out.Messages[0].UserReaction)

		assert.Equal(t, int64(91002), out.Messages[1].ID)
		assert.False(t, out.Messages[1].Visibility)
		assert.True(t, out.Messages[1].SenderIsDeleted)
		assert.Equal(t, message_models.DeletedUserUsername, out.Messages[1].SenderUsername)
		assert.NotNil(t, out.Messages[1].ReactionCounts)
		assert.Empty(t, out.Messages[1].ReactionCounts)

		assert.Equal(t, int64(91003), out.Messages[2].ID)
		assert.Equal(t, "bob_sync", out.Messages[2].SenderUsername)
		assert.Equal(t, map[string]int{"🔥": 3, "👍": 1}, out.Messages[2].ReactionCounts)

		// Byte-for-byte JSON equivalence with encoding/json
		refJSON, err := json.Marshal(out)
		require.NoError(t, err)
		assert.Equal(t, string(refJSON), w.Body.String())
	})
}
