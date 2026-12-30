package member_service_test

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/conversation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/member_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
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

func TestAcceptCommunityRequest_PublicVsPrivateCommunityHooks(t *testing.T) {
	test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(1))
	ctx := context.Background()
	defer time.Sleep(40 * time.Millisecond)

	pubConv := conversation_models.ConversationPayload{
		ID:        8001,
		Type:      variables.ConversationTypeCommunityPub,
		Title:     "Public Comm",
		State:     variables.ConversationStateActive,
		Lang:      "fr",
		Settings:  conversation_models.DefaultConversationSettings(variables.ConversationTypeCommunityPub),
		CreatedAt: domain.NowMillis(),
		UpdatedAt: domain.NowMillis(),
	}
	privConv := conversation_models.ConversationPayload{
		ID:        8002,
		Type:      variables.ConversationTypeCommunityPriv,
		Title:     "Private Comm",
		State:     variables.ConversationStateActive,
		Settings:  conversation_models.DefaultConversationSettings(variables.ConversationTypeCommunityPriv),
		CreatedAt: domain.NowMillis(),
		UpdatedAt: domain.NowMillis(),
	}
	require.NoError(t, object_cache_service.SetConversationInObjectCache(ctx, pubConv))
	require.NoError(t, object_cache_service.SetConversationInObjectCache(ctx, privConv))
	require.NoError(t, redis.SpeedCommunity.SetObject(ctx, pubConv.ID, lite_models.CommunityLiteRequest{
		ID:          pubConv.ID,
		Name:        pubConv.Title,
		MemberCount: 10,
	}))

	for _, c := range []conversation_models.ConversationPayload{pubConv, privConv} {
		require.NoError(t, object_cache_service.SetMemberInObjectCache(ctx, member_models.MemberPayload{
			ID:             c.ID*10 + 1,
			ConversationID: c.ID,
			UserID:         501,
			Role:           variables.MemberRoleOwner,
			Settings:       member_models.DefaultMemberSettings(c.Type),
			JoinedAt:       domain.NowMillis(),
			CreatedAt:      domain.NowMillis(),
			UpdatedAt:      domain.NowMillis(),
		}))
		require.NoError(t, object_cache_service.SetMemberInObjectCache(ctx, member_models.MemberPayload{
			ID:             c.ID*10 + 2,
			ConversationID: c.ID,
			UserID:         502,
			Role:           variables.MemberRolePending,
			Settings:       member_models.DefaultMemberSettings(c.Type),
			JoinedAt:       domain.NowMillis(),
			CreatedAt:      domain.NowMillis(),
			UpdatedAt:      domain.NowMillis(),
		}))
	}

	outPub, err := member_service.AcceptCommunityRequest(ctx, 501, member_models.AcceptCommunityRequestInput{
		ConversationID: pubConv.ID,
		TargetUserID:   502,
	})
	require.NoError(t, err)
	assert.Greater(t, outPub.InboxUpdateAt, int64(0))

	outPriv, err := member_service.AcceptCommunityRequest(ctx, 501, member_models.AcceptCommunityRequestInput{
		ConversationID: privConv.ID,
		TargetUserID:   502,
	})
	require.NoError(t, err)
	assert.Greater(t, outPriv.InboxUpdateAt, int64(0))

	// Vérification Object Cache, Speed Cache, ConvParticipants, SpeedCommunity.MemberCount et InboxActivity
	updatedObj, err := object_cache_service.GetMemberFromObjectCache(ctx, pubConv.ID, 502)
	require.NoError(t, err)
	assert.Equal(t, variables.MemberRoleNormal, updatedObj.Role)

	var updatedLite lite_models.MemberLiteRequest
	require.NoError(t, redis.ConvMembers.GetObjectCompositeInt64(ctx, pubConv.ID, 502, &updatedLite))
	assert.Equal(t, variables.MemberRoleNormal, updatedLite.Role)

	isPart, err := redis.ConvParticipants.SIsMember(ctx, pubConv.ID, 502)
	require.NoError(t, err)
	assert.True(t, isPart)

	var commLite lite_models.CommunityLiteRequest
	require.NoError(t, redis.SpeedCommunity.GetObject(ctx, pubConv.ID, &commLite))
	assert.Equal(t, 11, commLite.MemberCount)

	callerAct, err := redis.InboxActivity.GetInt64(ctx, 501)
	require.NoError(t, err)
	assert.Greater(t, callerAct, int64(0))

	targetAct, err := redis.InboxActivity.GetInt64(ctx, 502)
	require.NoError(t, err)
	assert.Greater(t, targetAct, int64(0))

	comms, err := cache_service.GetUserPublicCommunities(ctx, 502)
	require.NoError(t, err)
	assert.Contains(t, comms, pubConv.ID)
	assert.NotContains(t, comms, privConv.ID)

	dates := cache_service.CommunityRecoTrailingDates(domain.NowTime(), 7)
	growthMap, err := cache_service.GetCommunity7DayGrowthCounts(ctx, []int64{pubConv.ID, privConv.ID}, dates)
	require.NoError(t, err)
	assert.Equal(t, int64(1), growthMap[pubConv.ID])
	assert.Equal(t, int64(0), growthMap[privConv.ID])
}

func TestAcceptCommunityRequest_GuardsAndAsyncSystemMessage(t *testing.T) {
	test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(1))
	ctx := context.Background()
	defer time.Sleep(80 * time.Millisecond)

	now := domain.NowMillis()
	conv := conversation_models.ConversationPayload{
		ID:        8010,
		Type:      variables.ConversationTypeCommunityPub,
		Title:     "Guarded Comm",
		State:     variables.ConversationStateActive,
		Lang:      "fr",
		Settings:  conversation_models.DefaultConversationSettings(variables.ConversationTypeCommunityPub),
		CreatedAt: now,
		UpdatedAt: now,
	}
	require.NoError(t, object_cache_service.SetConversationInObjectCache(ctx, conv))
	require.NoError(t, object_cache_service.SetMemberInObjectCache(ctx, member_models.MemberPayload{
		ID: 80101, ConversationID: conv.ID, UserID: 601, Role: variables.MemberRoleAdmin,
		Settings: member_models.DefaultMemberSettings(conv.Type), JoinedAt: now, CreatedAt: now, UpdatedAt: now,
	}))
	require.NoError(t, object_cache_service.SetMemberInObjectCache(ctx, member_models.MemberPayload{
		ID: 80102, ConversationID: conv.ID, UserID: 602, Role: variables.MemberRoleNormal,
		Settings: member_models.DefaultMemberSettings(conv.Type), JoinedAt: now, CreatedAt: now, UpdatedAt: now,
	}))
	require.NoError(t, object_cache_service.SetMemberInObjectCache(ctx, member_models.MemberPayload{
		ID: 80103, ConversationID: conv.ID, UserID: 603, Role: variables.MemberRoleBanned,
		Settings: member_models.DefaultMemberSettings(conv.Type), JoinedAt: now, CreatedAt: now, UpdatedAt: now,
	}))
	require.NoError(t, object_cache_service.SetMemberInObjectCache(ctx, member_models.MemberPayload{
		ID: 80104, ConversationID: conv.ID, UserID: 604, Role: variables.MemberRolePending,
		Settings: member_models.DefaultMemberSettings(conv.Type), JoinedAt: now, CreatedAt: now, UpdatedAt: now,
	}))
	require.NoError(t, redis.ConvParticipants.SAdd(ctx, conv.ID, 601, 602))
	require.NoError(t, redis.UsersLite.SetObject(ctx, 601, lite_models.UserLiteRequest{ID: 601, Username: "admin_601"}))
	require.NoError(t, redis.UsersLite.SetObject(ctx, 604, lite_models.UserLiteRequest{ID: 604, Username: "pending_604", ProfilePictureID: 99}))

	// 1. Membre normal (non admin) -> 403 Forbidden
	_, err := member_service.AcceptCommunityRequest(ctx, 602, member_models.AcceptCommunityRequestInput{
		ConversationID: conv.ID, TargetUserID: 604,
	})
	require.Error(t, err)
	appErr, ok := numan_error.AsAppError(err)
	require.True(t, ok)
	assert.Equal(t, http.StatusForbidden, appErr.HTTPStatus)

	// 2. Membre banni -> 403 Forbidden
	_, err = member_service.AcceptCommunityRequest(ctx, 603, member_models.AcceptCommunityRequestInput{
		ConversationID: conv.ID, TargetUserID: 604,
	})
	require.Error(t, err)
	appErr, ok = numan_error.AsAppError(err)
	require.True(t, ok)
	assert.Equal(t, http.StatusForbidden, appErr.HTTPStatus)

	// 3. Cible déjà membre actif (non pending) -> 400 Bad Request
	_, err = member_service.AcceptCommunityRequest(ctx, 601, member_models.AcceptCommunityRequestInput{
		ConversationID: conv.ID, TargetUserID: 602,
	})
	require.Error(t, err)
	appErr, ok = numan_error.AsAppError(err)
	require.True(t, ok)
	assert.Equal(t, http.StatusBadRequest, appErr.HTTPStatus)

	// 4. Acceptation valide avec profils UsersLite présents (déclenche Step 6 préchargé)
	out, err := member_service.AcceptCommunityRequest(ctx, 601, member_models.AcceptCommunityRequestInput{
		ConversationID: conv.ID, TargetUserID: 604,
	})
	require.NoError(t, err)
	assert.Greater(t, out.InboxUpdateAt, int64(0))
}
