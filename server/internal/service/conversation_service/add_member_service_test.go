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

func TestAddMembersToConversation_PublicCommunityHooksIdempotent(t *testing.T) {
	test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(1))
	ctx := context.Background()
	defer time.Sleep(40 * time.Millisecond)

	conv := conversation_models.ConversationPayload{
		ID:        6201,
		Type:      variables.ConversationTypeCommunityPub,
		Title:     "Open Community",
		State:     variables.ConversationStateActive,
		Lang:      "fr",
		Settings:  conversation_models.ConversationSettings{AddMemberPermission: true},
		CreatedAt: domain.NowMillis(),
		UpdatedAt: domain.NowMillis(),
	}
	owner := member_models.MemberPayload{
		ID:             9201,
		ConversationID: conv.ID,
		UserID:         301,
		Role:           variables.MemberRoleOwner,
		Settings:       member_models.DefaultMemberSettings(conv.Type),
		JoinedAt:       domain.NowMillis(),
		CreatedAt:      domain.NowMillis(),
		UpdatedAt:      domain.NowMillis(),
	}
	require.NoError(t, object_cache_service.SetConversationInObjectCache(ctx, conv))
	require.NoError(t, object_cache_service.SetMemberInObjectCache(ctx, owner))
	require.NoError(t, redis.ConvParticipants.SAdd(ctx, conv.ID, owner.UserID))
	require.NoError(t, redis.UsersLite.SetObject(ctx, int64(301), lite_models.UserLiteRequest{ID: 301, Username: "owner"}))
	require.NoError(t, redis.UsersLite.SetObject(ctx, int64(303), lite_models.UserLiteRequest{ID: 303, Username: "added_user", ConversationPermission: 0, AddGroupPermission: 0}))

	dates := cache_service.CommunityRecoTrailingDates(domain.NowTime(), 7)

	_, err := conversation_service.AddMembersToConversation(ctx, 301, conversation_models.AddMemberInput{
		ConversationID: conv.ID,
		ParticipantIDs: []int64{303},
	})
	require.NoError(t, err)

	comms, err := cache_service.GetUserPublicCommunities(ctx, 303)
	require.NoError(t, err)
	assert.Contains(t, comms, conv.ID)

	growthMap, err := cache_service.GetCommunity7DayGrowthCounts(ctx, []int64{conv.ID}, dates)
	require.NoError(t, err)
	assert.Equal(t, int64(1), growthMap[conv.ID])

	// Duplicate add must not inflate 7d growth
	_, err = conversation_service.AddMembersToConversation(ctx, 301, conversation_models.AddMemberInput{
		ConversationID: conv.ID,
		ParticipantIDs: []int64{303},
	})
	require.NoError(t, err)

	growthMap, err = cache_service.GetCommunity7DayGrowthCounts(ctx, []int64{conv.ID}, dates)
	require.NoError(t, err)
	assert.Equal(t, int64(1), growthMap[conv.ID])
}

func TestAddMembersToConversation_BatchPrivacyAndCaches(t *testing.T) {
	test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(1))
	ctx := context.Background()
	defer time.Sleep(40 * time.Millisecond)

	now := domain.NowMillis()
	conv := conversation_models.ConversationPayload{
		ID:        6202,
		Type:      variables.ConversationTypeCommunityPub,
		Title:     "Batch Community",
		State:     variables.ConversationStateActive,
		Lang:      "fr",
		Settings:  conversation_models.ConversationSettings{AddMemberPermission: true},
		CreatedAt: now,
		UpdatedAt: now,
	}
	owner := member_models.MemberPayload{
		ID:             9202,
		ConversationID: conv.ID,
		UserID:         401,
		Role:           variables.MemberRoleOwner,
		Settings:       member_models.DefaultMemberSettings(conv.Type),
		JoinedAt:       now,
		CreatedAt:      now,
		UpdatedAt:      now,
	}
	require.NoError(t, object_cache_service.SetConversationInObjectCache(ctx, conv))
	require.NoError(t, object_cache_service.SetMemberInObjectCache(ctx, owner))
	require.NoError(t, redis.ConvParticipants.SAdd(ctx, conv.ID, owner.UserID))
	require.NoError(t, redis.SpeedCommunity.SetObject(ctx, conv.ID, lite_models.CommunityLiteRequest{
		ID:          conv.ID,
		Name:        conv.Title,
		MemberCount: 1,
	}))

	require.NoError(t, redis.UsersLite.SetObject(ctx, int64(401), lite_models.UserLiteRequest{ID: 401, Username: "owner_401"}))
	require.NoError(t, redis.UsersLite.SetObject(ctx, int64(402), lite_models.UserLiteRequest{ID: 402, Username: "open_402", ConversationPermission: 0, AddGroupPermission: 0}))
	require.NoError(t, redis.UsersLite.SetObject(ctx, int64(403), lite_models.UserLiteRequest{ID: 403, Username: "friend_403", ConversationPermission: 2, AddGroupPermission: 1}))
	require.NoError(t, redis.UsersLite.SetObject(ctx, int64(404), lite_models.UserLiteRequest{ID: 404, Username: "blocked_404", ConversationPermission: 0, AddGroupPermission: 0}))
	require.NoError(t, redis.UsersLite.SetObject(ctx, int64(405), lite_models.UserLiteRequest{ID: 405, Username: "stranger_405", ConversationPermission: 2, AddGroupPermission: 0}))

	// Relations (SpeedRelations[callerID][targetID]): 403=friend, 404=blocked, 402=none, 405=none
	require.NoError(t, redis.SpeedRelations.HSet(ctx, int64(401), "402", variables.RelationStateNone))
	require.NoError(t, redis.SpeedRelations.HSet(ctx, int64(401), "403", variables.RelationStateFriend))
	require.NoError(t, redis.SpeedRelations.HSet(ctx, int64(401), "404", variables.RelationStateBlocked))
	require.NoError(t, redis.SpeedRelations.HSet(ctx, int64(401), "405", variables.RelationStateNone))

	out, err := conversation_service.AddMembersToConversation(ctx, 401, conversation_models.AddMemberInput{
		ConversationID: conv.ID,
		ParticipantIDs: []int64{401, 402, 403, 404, 405},
	})
	require.NoError(t, err)

	assert.Equal(t, []int64{402, 403}, out.AddedUserIDs)
	assert.Equal(t, []int64{404, 405}, out.RejectedUserIDs)
	assert.Empty(t, out.InvitedUserIDs)
	assert.Greater(t, out.InboxUpdateAt, int64(0))

	// Vérifier Object Cache, Speed Cache, SpeedCommunity MemberCount, et UserPublicComms
	for _, uid := range []int64{402, 403} {
		mem, errMem := object_cache_service.GetMemberFromObjectCache(ctx, conv.ID, uid)
		require.NoError(t, errMem)
		assert.Equal(t, uid, mem.UserID)
		assert.Equal(t, variables.MemberRoleNormal, mem.Role)

		isPart, errPart := redis.ConvParticipants.SIsMember(ctx, conv.ID, uid)
		require.NoError(t, errPart)
		assert.True(t, isPart)

		comms, errComms := cache_service.GetUserPublicCommunities(ctx, uid)
		require.NoError(t, errComms)
		assert.Contains(t, comms, conv.ID)
	}

	var commLite lite_models.CommunityLiteRequest
	require.NoError(t, redis.SpeedCommunity.GetObject(ctx, conv.ID, &commLite))
	assert.Equal(t, 3, commLite.MemberCount)

	dates := cache_service.CommunityRecoTrailingDates(domain.NowTime(), 7)
	growthMap, err := cache_service.GetCommunity7DayGrowthCounts(ctx, []int64{conv.ID}, dates)
	require.NoError(t, err)
	assert.Equal(t, int64(2), growthMap[conv.ID])
}
