package message_service_test

import (
	"context"
	"database/sql/driver"
	"fmt"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/conversation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/member_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/message_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	repoRedis "github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/message_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vmihailenco/msgpack/v5"
)

func TestGetMessages_DeletedSenderSentinelAndMediaUnavailable(t *testing.T) {
	ctx := context.Background()
	_ = test.SetupTestRedis(t)

	convID := int64(500)
	callerID := int64(10)
	msgID := int64(9001)

	memberBytes, errMarshal := msgpack.Marshal(lite_models.MemberLiteRequest{
		ConversationID: convID,
		UserID:         callerID,
		Role:           variables.MemberRoleNormal,
	})
	require.NoError(t, errMarshal)

	// Seed caller membership (normal member), conversation, message index, and dissociated message (sender_id = 0)
	require.NoError(t, repoRedis.ConvMembers.HSet(ctx, convID, fmt.Sprintf("%d", callerID), memberBytes))
	require.NoError(t, object_cache_service.SetMemberInObjectCache(ctx, member_models.MemberPayload{
		ID:             1,
		ConversationID: convID,
		UserID:         callerID,
		Role:           variables.MemberRoleNormal,
	}))
	require.NoError(t, object_cache_service.SetConversationInObjectCache(ctx, conversation_models.ConversationPayload{
		ID:   convID,
		Type: variables.ConversationTypeDirect,
	}))
	require.NoError(t, repoRedis.MessagesIndex.ZAdd(ctx, convID, 1700000000, fmt.Sprintf("%d", msgID)))
	require.NoError(t, object_cache_service.SetMessageInObjectCache(ctx, message_models.MessagePayload{
		ID:             msgID,
		ConversationID: convID,
		SenderID:       0, // GDPR dissociated sender sentinel
		MessageType:    variables.MessageTypeText,
		Visibility:     true,
		Content:        "Ancien message conservé pour le tiers",
		Attachments: map[string]any{
			"media_unavailable": true,
			"placeholder":       "[media_unavailable]",
		},
	}))

	test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
		return test.NewMockRows([]string{"id"}, nil), nil
	}, nil)

	views, err := message_service.GetMessages(ctx, callerID, message_models.GetMessagesInput{
		ConversationID: convID,
		Limit:          1,
		Direction:      "top",
	})
	require.NoError(t, err)
	require.Len(t, views, 1)

	assert.Equal(t, int64(0), views[0].SenderID)
	assert.Equal(t, message_models.DeletedUserUsername, views[0].SenderUsername)
	assert.True(t, views[0].SenderIsDeleted)
	assert.Equal(t, true, views[0].Attachments["media_unavailable"])
	assert.Equal(t, "[media_unavailable]", views[0].Attachments["placeholder"])
}
