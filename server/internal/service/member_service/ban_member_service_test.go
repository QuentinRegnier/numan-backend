package member_service_test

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
	"github.com/QuentinRegnier/numan-backend/server/internal/service/member_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBanMember_RemovesUserFromPublicCommunitiesIndex(t *testing.T) {
	test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(1))
	ctx := context.Background()
	defer time.Sleep(40 * time.Millisecond)

	pubConv := conversation_models.ConversationPayload{
		ID:        8101,
		Type:      variables.ConversationTypeCommunityPub,
		Title:     "Public Comm",
		State:     variables.ConversationStateActive,
		Lang:      "fr",
		Settings:  conversation_models.DefaultConversationSettings(variables.ConversationTypeCommunityPub),
		CreatedAt: domain.NowMillis(),
		UpdatedAt: domain.NowMillis(),
	}
	require.NoError(t, object_cache_service.SetConversationInObjectCache(ctx, pubConv))
	require.NoError(t, object_cache_service.SetMemberInObjectCache(ctx, member_models.MemberPayload{
		ID:             81011,
		ConversationID: pubConv.ID,
		UserID:         501,
		Role:           variables.MemberRoleOwner,
		Settings:       member_models.DefaultMemberSettings(pubConv.Type),
		JoinedAt:       domain.NowMillis(),
		CreatedAt:      domain.NowMillis(),
		UpdatedAt:      domain.NowMillis(),
	}))
	require.NoError(t, object_cache_service.SetMemberInObjectCache(ctx, member_models.MemberPayload{
		ID:             81012,
		ConversationID: pubConv.ID,
		UserID:         502,
		Role:           variables.MemberRoleNormal,
		Settings:       member_models.DefaultMemberSettings(pubConv.Type),
		JoinedAt:       domain.NowMillis(),
		CreatedAt:      domain.NowMillis(),
		UpdatedAt:      domain.NowMillis(),
	}))
	_, err := cache_service.AddUserPublicCommunity(ctx, 502, pubConv.ID)
	require.NoError(t, err)

	_, err = member_service.BanMember(ctx, 501, member_models.BanMemberInput{
		ConversationID: pubConv.ID,
		TargetUserID:   502,
	})
	require.NoError(t, err)

	commsAfterBan, err := cache_service.GetUserPublicCommunities(ctx, 502)
	require.NoError(t, err)
	assert.NotContains(t, commsAfterBan, pubConv.ID)
}

func TestBanMember_FusedCorePipelineUpdatesAllCachesAndDecrementsCommunityCount(t *testing.T) {
	test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(1))
	ctx := context.Background()
	defer time.Sleep(40 * time.Millisecond)

	now := domain.NowMillis()
	pubConv := conversation_models.ConversationPayload{
		ID:        8201,
		Type:      variables.ConversationTypeCommunityPub,
		Title:     "Public Comm Fused",
		State:     variables.ConversationStateActive,
		Lang:      "fr",
		Settings:  conversation_models.DefaultConversationSettings(variables.ConversationTypeCommunityPub),
		CreatedAt: now,
		UpdatedAt: now,
	}
	require.NoError(t, object_cache_service.SetConversationInObjectCache(ctx, pubConv))
	require.NoError(t, cache_service.StoreCommunityLiteInSpeedCache(ctx, lite_models.CommunityLiteRequest{
		ID: pubConv.ID, Name: pubConv.Title, MemberCount: 5,
	}))
	require.NoError(t, object_cache_service.SetMemberInObjectCache(ctx, member_models.MemberPayload{
		ID: 82011, ConversationID: pubConv.ID, UserID: 601, Role: variables.MemberRoleOwner,
		Settings: member_models.DefaultMemberSettings(pubConv.Type), JoinedAt: now, CreatedAt: now, UpdatedAt: now,
	}))
	require.NoError(t, object_cache_service.SetMemberInObjectCache(ctx, member_models.MemberPayload{
		ID: 82012, ConversationID: pubConv.ID, UserID: 602, Role: variables.MemberRoleNormal,
		Settings: member_models.DefaultMemberSettings(pubConv.Type), JoinedAt: now, CreatedAt: now, UpdatedAt: now,
	}))
	require.NoError(t, redis.ConvParticipants.SAdd(ctx, pubConv.ID, int64(601), int64(602)))
	_, err := cache_service.AddUserPublicCommunity(ctx, 602, pubConv.ID)
	require.NoError(t, err)

	out, err := member_service.BanMember(ctx, 601, member_models.BanMemberInput{
		ConversationID: pubConv.ID,
		TargetUserID:   602,
	})
	require.NoError(t, err)
	assert.Greater(t, out.InboxUpdateAt, int64(0))

	// Verify Object Cache updated
	objMem, err := object_cache_service.GetMemberFromObjectCache(ctx, pubConv.ID, 602)
	require.NoError(t, err)
	assert.Equal(t, variables.MemberRoleBanned, objMem.Role)
	assert.Greater(t, objMem.FrozenMessageID, int64(0))

	// Verify Speed Cache ConvMembers updated & removed from ConvParticipants
	var speedMem lite_models.MemberLiteRequest
	require.NoError(t, redis.ConvMembers.GetObjectCompositeInt64(ctx, pubConv.ID, 602, &speedMem))
	assert.Equal(t, variables.MemberRoleBanned, speedMem.Role)
	assert.Equal(t, objMem.FrozenMessageID, speedMem.FrozenMessageID)

	parts, err := redis.GetConvParticipantsInt64(ctx, pubConv.ID)
	require.NoError(t, err)
	assert.Equal(t, []int64{601}, parts)

	// Verify SpeedCommunity MemberCount decremented 5 -> 4
	var commLite lite_models.CommunityLiteRequest
	require.NoError(t, redis.SpeedCommunity.GetObjectInt64(ctx, pubConv.ID, &commLite))
	assert.Equal(t, 4, commLite.MemberCount)

	// Verify UserPublicComms removed
	comms, err := cache_service.GetUserPublicCommunities(ctx, 602)
	require.NoError(t, err)
	assert.NotContains(t, comms, pubConv.ID)
}
