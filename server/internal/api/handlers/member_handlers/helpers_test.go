package member_handlers_test

import (
	"context"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/member_handlers"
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

func setupMemberTestRouter(callerID any) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	if callerID != nil {
		r.Use(func(c *gin.Context) {
			c.Set("userID", callerID)
			c.Next()
		})
	}
	r.POST("/conversation/community/members/requests/accept", member_handlers.AcceptCommunityRequestHandler)
	r.DELETE("/group/user/ban/set", member_handlers.BanMemberHandler)
	r.DELETE("/group/promote/delete", member_handlers.DemoteMemberHandler)
	r.POST("/group/user/ban/get", member_handlers.GetBannedMembersHandler)
	r.POST("/conversation/community/members/requests/get", member_handlers.GetCommunityRequestsHandler)
	r.POST("/conversation/members/get", member_handlers.GetConversationMembersHandler)
	r.POST("/conversations/members/muted", member_handlers.GetMutedMembersHandler)
	r.POST("/conversations/members/mute", member_handlers.MuteMemberHandler)
	r.POST("/group/promote/set", member_handlers.PromoteMemberHandler)
	r.POST("/conversation/community/members/requests/refusal", member_handlers.RefuseCommunityRequestHandler)
	r.POST("/group/user/ban/delete", member_handlers.UnbanMembersHandler)
	r.PATCH("/conversation/settings", member_handlers.UpdateMemberSettingsHandler)
	return r
}

func seedMemberConvL1(t testing.TB, convID, ownerID, targetID int64, targetRole int) {
	t.Helper()
	ctx := context.Background()
	now := domain.NowMillis()

	conv := conversation_models.ConversationPayload{
		ID:        convID,
		Type:      variables.ConversationTypeCommunityPub,
		Title:     "Member Test Community",
		State:     variables.ConversationStateActive,
		Lang:      "fr",
		Settings:  conversation_models.ConversationSettings{AddMemberPermission: true},
		CreatedAt: now,
		UpdatedAt: now,
	}
	owner := member_models.MemberPayload{
		ID: convID*10 + 1, ConversationID: convID, UserID: ownerID, Role: variables.MemberRoleOwner,
		Settings: member_models.DefaultMemberSettings(conv.Type), JoinedAt: now, CreatedAt: now, UpdatedAt: now,
	}
	require.NoError(t, object_cache_service.SetConversationInObjectCache(ctx, conv))
	require.NoError(t, object_cache_service.SetMemberInObjectCache(ctx, owner))
	require.NoError(t, redis.ConvParticipants.SAdd(ctx, convID, ownerID))
	require.NoError(t, redis.UsersLite.SetObject(ctx, ownerID, lite_models.UserLiteRequest{ID: ownerID, Username: "owner_m"}))

	if targetID > 0 {
		target := member_models.MemberPayload{
			ID: convID*10 + 2, ConversationID: convID, UserID: targetID, Role: targetRole,
			Settings: member_models.DefaultMemberSettings(conv.Type), JoinedAt: now, CreatedAt: now, UpdatedAt: now,
		}
		require.NoError(t, object_cache_service.SetMemberInObjectCache(ctx, target))
		if targetRole >= variables.MemberRoleNormal {
			require.NoError(t, redis.ConvParticipants.SAdd(ctx, convID, targetID))
		}
		require.NoError(t, redis.UsersLite.SetObject(ctx, targetID, lite_models.UserLiteRequest{ID: targetID, Username: "target_m"}))
	}
}
