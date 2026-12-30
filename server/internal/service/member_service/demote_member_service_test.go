package member_service_test

import (
	"context"
	"database/sql/driver"
	"net/http"
	"strings"
	"sync/atomic"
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

func TestDemoteMember_FusedPipelineUpdatesAllCachesAndQueuesWriteBehind(t *testing.T) {
	test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(1))
	ctx := context.Background()
	defer time.Sleep(40 * time.Millisecond)

	now := domain.NowMillis()
	convID := int64(8301)
	ownerID := int64(701)
	adminID := int64(702)

	pubConv := conversation_models.ConversationPayload{
		ID:        convID,
		Type:      variables.ConversationTypeCommunityPub,
		Title:     "Demote Test Community",
		State:     variables.ConversationStateActive,
		Lang:      "fr",
		Settings:  conversation_models.DefaultConversationSettings(variables.ConversationTypeCommunityPub),
		CreatedAt: now,
		UpdatedAt: now,
	}
	require.NoError(t, object_cache_service.SetConversationInObjectCache(ctx, pubConv))
	require.NoError(t, cache_service.StoreCommunityLiteInSpeedCache(ctx, lite_models.CommunityLiteRequest{
		ID: convID, Name: pubConv.Title, MemberCount: 5,
	}))
	require.NoError(t, object_cache_service.SetMemberInObjectCache(ctx, member_models.MemberPayload{
		ID: 83011, ConversationID: convID, UserID: ownerID, Role: variables.MemberRoleOwner,
		Settings: member_models.DefaultMemberSettings(pubConv.Type), JoinedAt: now, CreatedAt: now, UpdatedAt: now,
	}))
	require.NoError(t, object_cache_service.SetMemberInObjectCache(ctx, member_models.MemberPayload{
		ID: 83012, ConversationID: convID, UserID: adminID, Role: variables.MemberRoleAdmin,
		Settings: member_models.DefaultMemberSettings(pubConv.Type), JoinedAt: now, CreatedAt: now, UpdatedAt: now,
	}))
	require.NoError(t, redis.ConvParticipants.SAdd(ctx, convID, ownerID, adminID))
	require.NoError(t, redis.UsersLite.SetObjectInt64(ctx, ownerID, lite_models.UserLiteRequest{ID: ownerID, Username: "owner_demote"}))
	require.NoError(t, redis.UsersLite.SetObjectInt64(ctx, adminID, lite_models.UserLiteRequest{ID: adminID, Username: "admin_demote"}))

	out, err := member_service.DemoteMember(ctx, ownerID, member_models.DemoteMemberInput{
		ConversationID: convID,
		TargetUserID:   adminID,
	})
	require.NoError(t, err)
	assert.Greater(t, out.InboxUpdateAt, int64(0))

	// 1. Object Cache updated to MemberRoleNormal
	objMem, err := object_cache_service.GetMemberFromObjectCache(ctx, convID, adminID)
	require.NoError(t, err)
	assert.Equal(t, variables.MemberRoleNormal, objMem.Role)

	// 2. Speed Cache ConvMembers updated and target remains in ConvParticipants
	var speedMem lite_models.MemberLiteRequest
	require.NoError(t, redis.ConvMembers.GetObjectCompositeInt64(ctx, convID, adminID, &speedMem))
	assert.Equal(t, variables.MemberRoleNormal, speedMem.Role)

	parts, err := redis.GetConvParticipantsInt64(ctx, convID)
	require.NoError(t, err)
	assert.ElementsMatch(t, []int64{ownerID, adminID}, parts)

	// 3. SpeedCommunity MemberCount is unchanged (5 -> 5)
	var commLite lite_models.CommunityLiteRequest
	require.NoError(t, redis.SpeedCommunity.GetObjectInt64(ctx, convID, &commLite))
	assert.Equal(t, 5, commLite.MemberCount)

	// 4. InboxActivity updated for both caller and target
	callerAct, err := redis.InboxActivity.GetInt64(ctx, ownerID)
	require.NoError(t, err)
	assert.GreaterOrEqual(t, callerAct, out.InboxUpdateAt)

	targetAct, err := redis.InboxActivity.GetInt64(ctx, adminID)
	require.NoError(t, err)
	assert.GreaterOrEqual(t, targetAct, out.InboxUpdateAt)

	// 5. Write-Behind queue contains the EntityMembers ActionUpdate event
	depth, err := redis.TotalQueueDepth(ctx)
	require.NoError(t, err)
	assert.GreaterOrEqual(t, depth, int64(1))
}

func TestDemoteMember_AuthorizationAndIdempotence(t *testing.T) {
	test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(1))
	ctx := context.Background()

	now := domain.NowMillis()
	convID := int64(8302)
	ownerID := int64(711)
	adminID := int64(712)
	normalID := int64(713)
	bannedID := int64(714)

	seed := func(id, uid int64, role int) {
		require.NoError(t, object_cache_service.SetMemberInObjectCache(ctx, member_models.MemberPayload{
			ID: id, ConversationID: convID, UserID: uid, Role: role,
			Settings: member_models.DefaultMemberSettings(variables.ConversationTypeGroup),
			JoinedAt: now, CreatedAt: now, UpdatedAt: now,
		}))
	}
	seed(83021, ownerID, variables.MemberRoleOwner)
	seed(83022, adminID, variables.MemberRoleAdmin)
	seed(83023, normalID, variables.MemberRoleNormal)
	seed(83024, bannedID, variables.MemberRoleBanned)

	t.Run("non-owner caller gets 403 Forbidden", func(t *testing.T) {
		_, err := member_service.DemoteMember(ctx, adminID, member_models.DemoteMemberInput{
			ConversationID: convID, TargetUserID: normalID,
		})
		var appErr *numan_error.AppError
		require.ErrorAs(t, err, &appErr)
		assert.Equal(t, http.StatusForbidden, appErr.HTTPStatus)
		assert.Equal(t, numan_error.CodeForbidden, appErr.Code)
	})

	t.Run("owner cannot demote self (owner) -> 403 Forbidden", func(t *testing.T) {
		_, err := member_service.DemoteMember(ctx, ownerID, member_models.DemoteMemberInput{
			ConversationID: convID, TargetUserID: ownerID,
		})
		var appErr *numan_error.AppError
		require.ErrorAs(t, err, &appErr)
		assert.Equal(t, http.StatusForbidden, appErr.HTTPStatus)
		assert.Equal(t, numan_error.CodeForbidden, appErr.Code)
	})

	t.Run("banned target gets 400 Bad Request", func(t *testing.T) {
		_, err := member_service.DemoteMember(ctx, ownerID, member_models.DemoteMemberInput{
			ConversationID: convID, TargetUserID: bannedID,
		})
		var appErr *numan_error.AppError
		require.ErrorAs(t, err, &appErr)
		assert.Equal(t, http.StatusBadRequest, appErr.HTTPStatus)
		assert.Equal(t, numan_error.CodeInvalidPayload, appErr.Code)
	})

	t.Run("already normal member is idempotent no-op", func(t *testing.T) {
		out, err := member_service.DemoteMember(ctx, ownerID, member_models.DemoteMemberInput{
			ConversationID: convID, TargetUserID: normalID,
		})
		require.NoError(t, err)
		assert.Equal(t, int64(0), out.InboxUpdateAt)
	})
}

func TestDemoteMember_L3PostgresBatchFallback(t *testing.T) {
	test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(1))
	ctx := context.Background()
	defer time.Sleep(40 * time.Millisecond)

	now := domain.NowMillis()
	convID := int64(8303)
	ownerID := int64(721)
	adminID := int64(722)

	var batchCalls atomic.Int64
	test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
		if strings.Contains(query, "func_load_members_by_ids_batch") {
			batchCalls.Add(1)
			return test.NewMockRows(
				[]string{
					"id", "conversation_id", "user_id", "role", "settings", "joined_at",
					"unread_count", "frozen_message_id", "last_read_message_id", "created_at", "updated_at",
				},
				[][]driver.Value{
					{int64(83031), convID, ownerID, int64(variables.MemberRoleOwner), `{"is_muted":0,"mute_expire_at":0,"pinned":-1,"media_auto_download":true,"restricted_until":0}`, now, int64(0), int64(0), int64(0), now, now},
					{int64(83032), convID, adminID, int64(variables.MemberRoleAdmin), `{"is_muted":0,"mute_expire_at":0,"pinned":-1,"media_auto_download":true,"restricted_until":0}`, now, int64(2), int64(0), int64(0), now, now},
				},
			), nil
		}
		if strings.Contains(query, "func_get_conversation") {
			return test.NewMockRows(
				[]string{
					"id", "type", "title", "description", "avatar_id", "last_message_id",
					"state", "settings", "external_link", "lang", "is_partner", "pin_slot", "created_at", "updated_at",
				},
				[][]driver.Value{
					{convID, int64(variables.ConversationTypeGroup), "Group L3", "", int64(0), int64(0), int64(variables.ConversationStateActive), `{}`, nil, nil, false, int64(0), now, now},
				},
			), nil
		}
		if strings.Contains(query, "func_get_conversation_participant_ids") {
			return test.NewMockRows([]string{"user_id"}, [][]driver.Value{{ownerID}, {adminID}}), nil
		}
		return test.NewMockRows([]string{"id"}, nil), nil
	}, nil)

	out, err := member_service.DemoteMember(ctx, ownerID, member_models.DemoteMemberInput{
		ConversationID: convID,
		TargetUserID:   adminID,
	})
	require.NoError(t, err)
	assert.Greater(t, out.InboxUpdateAt, int64(0))
	assert.GreaterOrEqual(t, batchCalls.Load(), int64(1))

	objMem, err := object_cache_service.GetMemberFromObjectCache(ctx, convID, adminID)
	require.NoError(t, err)
	assert.Equal(t, variables.MemberRoleNormal, objMem.Role)
	assert.Equal(t, 2, objMem.UnreadCount)
}
