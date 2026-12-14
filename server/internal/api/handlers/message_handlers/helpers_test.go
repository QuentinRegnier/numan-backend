package message_handlers_test

import (
	"context"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/message_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/conversation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/member_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/message_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func setupMessageTestRouter(callerID any) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	if callerID != nil {
		r.Use(func(c *gin.Context) {
			c.Set("userID", callerID)
			c.Next()
		})
	}
	r.POST("/messages/get", message_handlers.GetMessagesHandler)
	r.POST("/messages/reactions/list", message_handlers.GetMessageReactionsHandler)
	return r
}

func seedMessageConvL1(t testing.TB, convID, userID int64) {
	t.Helper()
	ctx := context.Background()
	now := domain.NowMillis()
	conv := conversation_models.ConversationPayload{
		ID: convID, Type: variables.ConversationTypeGroup, Title: "Chat",
		State: variables.ConversationStateActive, CreatedAt: now, UpdatedAt: now,
	}
	member := member_models.MemberPayload{
		ID: convID*10 + 1, ConversationID: convID, UserID: userID, Role: variables.MemberRoleOwner,
		Settings: member_models.DefaultMemberSettings(conv.Type), JoinedAt: now, CreatedAt: now, UpdatedAt: now,
	}
	require.NoError(t, object_cache_service.SetConversationInObjectCache(ctx, conv))
	require.NoError(t, object_cache_service.SetMemberInObjectCache(ctx, member))
	require.NoError(t, object_cache_service.SetMessageInObjectCache(ctx, message_models.MessagePayload{
		ID: 9101, ConversationID: convID, SenderID: userID, Content: "Hello message", Visibility: true, CreatedAt: now, UpdatedAt: now,
	}))
	require.NoError(t, redis.ConvParticipants.SAdd(ctx, convID, userID))
}
