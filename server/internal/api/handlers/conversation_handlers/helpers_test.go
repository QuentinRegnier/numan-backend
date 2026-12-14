package conversation_handlers_test

import (
	"context"
	"strconv"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/conversation_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/conversation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/member_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func setupConversationTestRouter(callerID any) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	if callerID != nil {
		r.Use(func(c *gin.Context) {
			c.Set("userID", callerID)
			c.Next()
		})
	}
	r.POST("/group/user/set", conversation_handlers.AddMemberHandler)
	r.POST("/conversation/community/set", conversation_handlers.CreateCommunityHandler)
	r.POST("/conversation/set", conversation_handlers.CreateConversationHandler)
	r.POST("/conversation/get", conversation_handlers.GetConversationsHandler)
	r.POST("/conversation/user/get", conversation_handlers.GetUserConversationsHandler)
	r.POST("/conversation/watermarks/get", conversation_handlers.GetWatermarksHandler)
	r.POST("/group/join", conversation_handlers.JoinGroupHandler)
	r.DELETE("/conversation/delete", conversation_handlers.LeaveConversationHandler)
	r.POST("/conversation/pin", conversation_handlers.PinConversationHandler)
	r.POST("/conversation/suggest", conversation_handlers.SuggestContactsHandler)
	r.DELETE("/conversation/unpin", conversation_handlers.UnpinConversationHandler)
	r.PUT("/conversation/update", conversation_handlers.UpdateConversationHandler)
	return r
}

func seedGroupConversationL1(t testing.TB, convID, ownerID, memberID int64) {
	t.Helper()
	ctx := context.Background()
	now := domain.NowMillis()

	conv := conversation_models.ConversationPayload{
		ID:        convID,
		Type:      variables.ConversationTypeCommunityPub,
		Title:     "Test Community",
		State:     variables.ConversationStateActive,
		Lang:      "fr",
		Settings:  conversation_models.ConversationSettings{AddMemberPermission: true, WritePermission: 0},
		CreatedAt: now,
		UpdatedAt: now,
	}
	owner := member_models.MemberPayload{
		ID:             convID*10 + 1,
		ConversationID: convID,
		UserID:         ownerID,
		Role:           variables.MemberRoleOwner,
		Settings:       member_models.DefaultMemberSettings(conv.Type),
		JoinedAt:       now,
		CreatedAt:      now,
		UpdatedAt:      now,
	}
	require.NoError(t, object_cache_service.SetConversationInObjectCache(ctx, conv))
	require.NoError(t, object_cache_service.SetMemberInObjectCache(ctx, owner))
	require.NoError(t, redis.ConvParticipants.SAdd(ctx, convID, ownerID))
	require.NoError(t, redis.UsersLite.SetObject(ctx, ownerID, lite_models.UserLiteRequest{ID: ownerID, Username: "owner_user", Grade: variables.UserGradeModerator, TrustScore: 0.90}))
	require.NoError(t, redis.UserInbox.ZAdd(ctx, ownerID, float64(now), strconv.FormatInt(convID, 10)))

	if memberID > 0 {
		m := member_models.MemberPayload{
			ID:             convID*10 + 2,
			ConversationID: convID,
			UserID:         memberID,
			Role:           variables.MemberRoleNormal,
			Settings:       member_models.DefaultMemberSettings(conv.Type),
			JoinedAt:       now,
			CreatedAt:      now,
			UpdatedAt:      now,
		}
		require.NoError(t, object_cache_service.SetMemberInObjectCache(ctx, m))
		require.NoError(t, redis.ConvParticipants.SAdd(ctx, convID, memberID))
		require.NoError(t, redis.UsersLite.SetObject(ctx, memberID, lite_models.UserLiteRequest{ID: memberID, Username: "member_user", Grade: variables.UserGradeUser, TrustScore: 0.85}))
		require.NoError(t, redis.UserInbox.ZAdd(ctx, memberID, float64(now), strconv.FormatInt(convID, 10)))
	}
}
