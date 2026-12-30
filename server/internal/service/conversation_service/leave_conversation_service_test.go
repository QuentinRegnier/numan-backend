package conversation_service_test

import (
	"context"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/conversation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/member_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/conversation_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLeaveConversation_PublicCommunityMembershipAndExtinctionCleanup(t *testing.T) {
	test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(1))
	ctx := context.Background()
	defer time.Sleep(40 * time.Millisecond)

	conv := conversation_models.ConversationPayload{
		ID:        6301,
		Type:      variables.ConversationTypeCommunityPub,
		Title:     "Closing Community",
		State:     variables.ConversationStateActive,
		Lang:      "fr",
		PinSlot:   1,
		Settings:  conversation_models.DefaultConversationSettings(variables.ConversationTypeCommunityPub),
		CreatedAt: domain.NowMillis(),
		UpdatedAt: domain.NowMillis(),
	}
	owner := member_models.MemberPayload{
		ID:             9301,
		ConversationID: conv.ID,
		UserID:         301,
		Role:           variables.MemberRoleOwner,
		Settings:       member_models.DefaultMemberSettings(conv.Type),
		JoinedAt:       domain.NowMillis(),
		CreatedAt:      domain.NowMillis(),
		UpdatedAt:      domain.NowMillis(),
	}
	member := member_models.MemberPayload{
		ID:             9302,
		ConversationID: conv.ID,
		UserID:         302,
		Role:           variables.MemberRoleNormal,
		Settings:       member_models.DefaultMemberSettings(conv.Type),
		JoinedAt:       domain.NowMillis(),
		CreatedAt:      domain.NowMillis(),
		UpdatedAt:      domain.NowMillis(),
	}
	require.NoError(t, object_cache_service.SetConversationInObjectCache(ctx, conv))
	require.NoError(t, object_cache_service.SetMemberInObjectCache(ctx, owner))
	require.NoError(t, object_cache_service.SetMemberInObjectCache(ctx, member))
	require.NoError(t, redis.ConvParticipants.SAdd(ctx, conv.ID, owner.UserID, member.UserID))
	require.NoError(t, redis.UsersLite.SetObject(ctx, int64(301), lite_models.UserLiteRequest{ID: 301, Username: "owner"}))
	require.NoError(t, redis.UsersLite.SetObject(ctx, int64(302), lite_models.UserLiteRequest{ID: 302, Username: "member"}))

	_, err := cache_service.AddUserPublicCommunity(ctx, owner.UserID, conv.ID)
	require.NoError(t, err)
	_, err = cache_service.AddUserPublicCommunity(ctx, member.UserID, conv.ID)
	require.NoError(t, err)
	require.NoError(t, cache_service.UpsertRankedCommunityScore(ctx, "fr", conv.ID, 15.0))
	require.NoError(t, cache_service.SetCommunityPinInCache(ctx, "fr", 1, conv.ID))

	// Member 302 leaves -> removed from user:public_comms; community remains active
	_, err = conversation_service.LeaveConversation(ctx, 302, conversation_models.LeaveConversationInput{ConversationID: conv.ID})
	require.NoError(t, err)
	comms302, err := cache_service.GetUserPublicCommunities(ctx, 302)
	require.NoError(t, err)
	assert.NotContains(t, comms302, conv.ID)

	// Last participant (owner 301) leaves -> extinction cleans ranked ZSET + pins + PinSlot
	_, err = conversation_service.LeaveConversation(ctx, 301, conversation_models.LeaveConversationInput{ConversationID: conv.ID})
	require.NoError(t, err)

	comms301, err := cache_service.GetUserPublicCommunities(ctx, 301)
	require.NoError(t, err)
	assert.NotContains(t, comms301, conv.ID)

	_, foundRanked, err := cache_service.GetRankedCommunityScore(ctx, "fr", conv.ID)
	require.NoError(t, err)
	assert.False(t, foundRanked)

	pinsAfter, err := cache_service.GetCommunityPinsByLang(ctx, "fr")
	require.NoError(t, err)
	assert.Empty(t, pinsAfter)

	convObj, err := object_cache_service.GetConversationFromObjectCache(ctx, conv.ID)
	require.NoError(t, err)
	assert.Equal(t, 0, convObj.PinSlot)
}

func TestLeaveConversation_OwnerTransfer_SpeedCommunityCount_And_SyncLedger(t *testing.T) {
	test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(1))
	ctx := context.Background()
	now := domain.NowMillis()

	conv := conversation_models.ConversationPayload{
		ID: 6302, Type: variables.ConversationTypeCommunityPub, Title: "Transfer Comm",
		State: variables.ConversationStateActive, Lang: "fr",
		Settings:  conversation_models.DefaultConversationSettings(variables.ConversationTypeCommunityPub),
		CreatedAt: now, UpdatedAt: now,
	}
	owner := member_models.MemberPayload{
		ID: 9401, ConversationID: conv.ID, UserID: 401, Role: variables.MemberRoleOwner,
		Settings: member_models.DefaultMemberSettings(conv.Type), JoinedAt: now, CreatedAt: now, UpdatedAt: now,
	}
	admin := member_models.MemberPayload{
		ID: 9402, ConversationID: conv.ID, UserID: 402, Role: variables.MemberRoleAdmin,
		Settings: member_models.DefaultMemberSettings(conv.Type), JoinedAt: now, CreatedAt: now, UpdatedAt: now,
	}
	require.NoError(t, object_cache_service.SetConversationInObjectCache(ctx, conv))
	require.NoError(t, object_cache_service.SetMemberInObjectCache(ctx, owner))
	require.NoError(t, object_cache_service.SetMemberInObjectCache(ctx, admin))
	require.NoError(t, redis.ConvParticipants.SAdd(ctx, conv.ID, owner.UserID, admin.UserID))
	require.NoError(t, redis.ConvMembers.SetObjectCompositeInt64(ctx, conv.ID, owner.UserID, lite_models.MemberLiteRequest{
		ConversationID: conv.ID, UserID: owner.UserID, Role: variables.MemberRoleOwner, JoinedAt: now,
	}))
	require.NoError(t, redis.SpeedCommunity.SetObject(ctx, conv.ID, lite_models.CommunityLiteRequest{
		ID: conv.ID, Name: conv.Title, MemberCount: 2,
	}))

	// Owner leaving without NewOwnerID must be rejected (403)
	_, err := conversation_service.LeaveConversation(ctx, 401, conversation_models.LeaveConversationInput{ConversationID: conv.ID})
	require.Error(t, err)

	// Owner leaving with Admin 402 as NewOwnerID succeeds
	out, err := conversation_service.LeaveConversation(ctx, 401, conversation_models.LeaveConversationInput{ConversationID: conv.ID, NewOwnerID: 402})
	require.NoError(t, err)
	assert.Greater(t, out.InboxUpdateAt, int64(0))

	// Wait briefly for async sync ledger goroutine
	time.Sleep(40 * time.Millisecond)

	updatedAdmin, err := object_cache_service.GetMemberFromObjectCache(ctx, conv.ID, 402)
	require.NoError(t, err)
	assert.Equal(t, variables.MemberRoleOwner, updatedAdmin.Role)

	updatedOwner, err := object_cache_service.GetMemberFromObjectCache(ctx, conv.ID, 401)
	require.NoError(t, err)
	assert.Equal(t, variables.MemberRoleLeft, updatedOwner.Role)

	var speedComm lite_models.CommunityLiteRequest
	require.NoError(t, redis.SpeedCommunity.GetObject(ctx, conv.ID, &speedComm))
	assert.Equal(t, 1, speedComm.MemberCount)

	// Sync ledger recorded for both remaining participant (402) and leaving user (401)
	mod402, err := cache_service.GetModifiedConversationIDs(ctx, 402, 0)
	require.NoError(t, err)
	assert.Contains(t, mod402, conv.ID)

	mod401, err := cache_service.GetModifiedConversationIDs(ctx, 401, 0)
	require.NoError(t, err)
	assert.Contains(t, mod401, conv.ID)
}
