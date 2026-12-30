package conversation_service_test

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
	"github.com/QuentinRegnier/numan-backend/server/internal/service/conversation_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestJoinGroup_PublicCommunityHooks(t *testing.T) {
	test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(1))
	ctx := context.Background()
	defer time.Sleep(40 * time.Millisecond)

	require.NoError(t, redis.UsersLite.SetObject(ctx, int64(302), lite_models.UserLiteRequest{ID: 302, Username: "joiner"}))
	require.NoError(t, redis.UsersLite.SetObject(ctx, int64(304), lite_models.UserLiteRequest{ID: 304, Username: "pending_user"}))

	dates := cache_service.CommunityRecoTrailingDates(domain.NowTime(), 7)

	t.Run("direct join adds user:public_comms and increments 7d growth", func(t *testing.T) {
		openConv := conversation_models.ConversationPayload{
			ID:        6101,
			Type:      variables.ConversationTypeCommunityPub,
			Title:     "Open Community",
			State:     variables.ConversationStateActive,
			Lang:      "fr",
			Settings:  conversation_models.ConversationSettings{AddMemberPermission: true},
			CreatedAt: domain.NowMillis(),
			UpdatedAt: domain.NowMillis(),
		}
		require.NoError(t, object_cache_service.SetConversationInObjectCache(ctx, openConv))

		_, err := conversation_service.JoinGroup(ctx, 302, conversation_models.JoinGroupInput{
			ConversationID: openConv.ID,
			Internal:       true,
		})
		require.NoError(t, err)

		comms, err := cache_service.GetUserPublicCommunities(ctx, 302)
		require.NoError(t, err)
		assert.Contains(t, comms, openConv.ID)

		growthMap, err := cache_service.GetCommunity7DayGrowthCounts(ctx, []int64{openConv.ID}, dates)
		require.NoError(t, err)
		assert.Equal(t, int64(1), growthMap[openConv.ID])
	})

	t.Run("pending join request does not add user:public_comms or growth", func(t *testing.T) {
		approvalConv := conversation_models.ConversationPayload{
			ID:        6102,
			Type:      variables.ConversationTypeCommunityPub,
			Title:     "Approval Community",
			State:     variables.ConversationStateActive,
			Lang:      "fr",
			Settings:  conversation_models.ConversationSettings{JoinApprovalRequired: true},
			CreatedAt: domain.NowMillis(),
			UpdatedAt: domain.NowMillis(),
		}
		require.NoError(t, object_cache_service.SetConversationInObjectCache(ctx, approvalConv))

		_, err := conversation_service.JoinGroup(ctx, 304, conversation_models.JoinGroupInput{
			ConversationID: approvalConv.ID,
			External:       true,
		})
		require.NoError(t, err)

		comms, err := cache_service.GetUserPublicCommunities(ctx, 304)
		require.NoError(t, err)
		assert.NotContains(t, comms, approvalConv.ID)

		growthMap, err := cache_service.GetCommunity7DayGrowthCounts(ctx, []int64{approvalConv.ID}, dates)
		require.NoError(t, err)
		assert.Equal(t, int64(0), growthMap[approvalConv.ID])
	})
}

func TestJoinGroup_MemberLifecycleAndSpeedCommunityCount(t *testing.T) {
	test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(1))
	ctx := context.Background()
	defer time.Sleep(40 * time.Millisecond)

	now := domain.NowMillis()
	conv := conversation_models.ConversationPayload{
		ID:        6201,
		Type:      variables.ConversationTypeCommunityPub,
		Title:     "Lifecycle Community",
		State:     variables.ConversationStateActive,
		Lang:      "fr",
		Settings:  conversation_models.ConversationSettings{AddMemberPermission: true},
		CreatedAt: now,
		UpdatedAt: now,
	}
	require.NoError(t, object_cache_service.SetConversationInObjectCache(ctx, conv))
	require.NoError(t, redis.SpeedCommunity.SetObjectInt64(ctx, conv.ID, lite_models.CommunityLiteRequest{
		ID:          conv.ID,
		Name:        conv.Title,
		MemberCount: 10,
	}))

	t.Run("rejoin left member preserves ID and increments SpeedCommunity.MemberCount", func(t *testing.T) {
		const userID int64 = 401
		const existingMemberID int64 = 99401
		require.NoError(t, redis.UsersLite.SetObject(ctx, userID, lite_models.UserLiteRequest{ID: userID, Username: "returning_user"}))
		require.NoError(t, object_cache_service.SetMemberInObjectCache(ctx, member_models.MemberPayload{
			ID:             existingMemberID,
			ConversationID: conv.ID,
			UserID:         userID,
			Role:           variables.MemberRoleLeft,
			Settings:       member_models.DefaultMemberSettings(conv.Type),
			JoinedAt:       now - 10000,
			CreatedAt:      now - 10000,
			UpdatedAt:      now - 5000,
		}))

		out, err := conversation_service.JoinGroup(ctx, userID, conversation_models.JoinGroupInput{
			ConversationID: conv.ID,
			Internal:       true,
		})
		require.NoError(t, err)
		assert.Greater(t, out.InboxUpdateAt, int64(0))

		updatedMem, err := object_cache_service.GetMemberFromObjectCache(ctx, conv.ID, userID)
		require.NoError(t, err)
		assert.Equal(t, existingMemberID, updatedMem.ID)
		assert.Equal(t, variables.MemberRoleNormal, updatedMem.Role)

		var commLite lite_models.CommunityLiteRequest
		require.NoError(t, redis.SpeedCommunity.GetObjectInt64(ctx, conv.ID, &commLite))
		assert.Equal(t, 11, commLite.MemberCount)
	})

	t.Run("rejects banned, pending, and active members with exact status codes", func(t *testing.T) {
		cases := []struct {
			name       string
			userID     int64
			role       int
			wantStatus int
		}{
			{"banned", 402, variables.MemberRoleBanned, http.StatusForbidden},
			{"pending", 403, variables.MemberRolePending, http.StatusConflict},
			{"already_active", 404, variables.MemberRoleNormal, http.StatusBadRequest},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				require.NoError(t, object_cache_service.SetMemberInObjectCache(ctx, member_models.MemberPayload{
					ID:             99000 + tc.userID,
					ConversationID: conv.ID,
					UserID:         tc.userID,
					Role:           tc.role,
					Settings:       member_models.DefaultMemberSettings(conv.Type),
					JoinedAt:       now,
					CreatedAt:      now,
					UpdatedAt:      now,
				}))
				_, err := conversation_service.JoinGroup(ctx, tc.userID, conversation_models.JoinGroupInput{
					ConversationID: conv.ID,
					Internal:       true,
				})
				require.Error(t, err)
				appErr, ok := numan_error.AsAppError(err)
				require.True(t, ok)
				assert.Equal(t, tc.wantStatus, appErr.HTTPStatus)
			})
		}
	})
}

func TestJoinGroup_MultiTierRedisIsolation(t *testing.T) {
	_, _, _ = test.SetupTestRedisMultiTier(t)
	require.NoError(t, pkg.InitSnowflake(1))
	ctx := context.Background()
	defer time.Sleep(40 * time.Millisecond)

	now := domain.NowMillis()
	conv := conversation_models.ConversationPayload{
		ID:        6301,
		Type:      variables.ConversationTypeCommunityPub,
		Title:     "MultiTier Community",
		State:     variables.ConversationStateActive,
		Lang:      "fr",
		Settings:  conversation_models.ConversationSettings{AddMemberPermission: true},
		CreatedAt: now,
		UpdatedAt: now,
	}
	require.NoError(t, object_cache_service.SetConversationInObjectCache(ctx, conv))
	require.NoError(t, redis.UsersLite.SetObject(ctx, int64(501), lite_models.UserLiteRequest{ID: 501, Username: "mt_joiner"}))

	out, err := conversation_service.JoinGroup(ctx, 501, conversation_models.JoinGroupInput{
		ConversationID: conv.ID,
		Internal:       true,
	})
	require.NoError(t, err)
	assert.Greater(t, out.InboxUpdateAt, int64(0))

	mem, err := object_cache_service.GetMemberFromObjectCache(ctx, conv.ID, 501)
	require.NoError(t, err)
	assert.Equal(t, variables.MemberRoleNormal, mem.Role)

	comms, err := cache_service.GetUserPublicCommunities(ctx, 501)
	require.NoError(t, err)
	assert.Contains(t, comms, conv.ID)
}
