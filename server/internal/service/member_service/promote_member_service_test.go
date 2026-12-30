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
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/member_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPromoteMember_FusedCorePipelineUpdatesAllCachesAndInboxActivity(t *testing.T) {
	test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(1))
	ctx := context.Background()
	defer time.Sleep(40 * time.Millisecond)

	now := domain.NowMillis()
	conv := conversation_models.ConversationPayload{
		ID:        8301,
		Type:      variables.ConversationTypeCommunityPub,
		Title:     "Promote Fused Comm",
		State:     variables.ConversationStateActive,
		Lang:      "fr",
		Settings:  conversation_models.DefaultConversationSettings(variables.ConversationTypeCommunityPub),
		CreatedAt: now,
		UpdatedAt: now,
	}
	require.NoError(t, object_cache_service.SetConversationInObjectCache(ctx, conv))
	require.NoError(t, object_cache_service.SetMemberInObjectCache(ctx, member_models.MemberPayload{
		ID: 83011, ConversationID: conv.ID, UserID: 701, Role: variables.MemberRoleOwner,
		Settings: member_models.DefaultMemberSettings(conv.Type), JoinedAt: now, CreatedAt: now, UpdatedAt: now,
	}))
	require.NoError(t, object_cache_service.SetMemberInObjectCache(ctx, member_models.MemberPayload{
		ID: 83012, ConversationID: conv.ID, UserID: 702, Role: variables.MemberRoleNormal,
		Settings: member_models.DefaultMemberSettings(conv.Type), JoinedAt: now, CreatedAt: now, UpdatedAt: now,
	}))
	require.NoError(t, redis.ConvParticipants.SAdd(ctx, conv.ID, int64(701), int64(702)))
	require.NoError(t, redis.UsersLite.SetObjectInt64(ctx, 701, lite_models.UserLiteRequest{ID: 701, Username: "owner_701"}))
	require.NoError(t, redis.UsersLite.SetObjectInt64(ctx, 702, lite_models.UserLiteRequest{ID: 702, Username: "member_702"}))

	out, err := member_service.PromoteMember(ctx, 701, member_models.PromoteMemberInput{
		ConversationID: conv.ID,
		TargetUserID:   702,
	})
	require.NoError(t, err)
	assert.Greater(t, out.InboxUpdateAt, int64(0))

	// Verify Object Cache updated
	objMem, err := object_cache_service.GetMemberFromObjectCache(ctx, conv.ID, 702)
	require.NoError(t, err)
	assert.Equal(t, variables.MemberRoleAdmin, objMem.Role)

	// Verify Speed Cache ConvMembers updated
	var speedMem lite_models.MemberLiteRequest
	require.NoError(t, redis.ConvMembers.GetObjectCompositeInt64(ctx, conv.ID, 702, &speedMem))
	assert.Equal(t, variables.MemberRoleAdmin, speedMem.Role)

	// Verify target stays in ConvParticipants
	parts, err := redis.GetConvParticipantsInt64(ctx, conv.ID)
	require.NoError(t, err)
	assert.Contains(t, parts, int64(702))

	// Verify InboxActivity updated for both caller and target
	callerActRaw, err := redis.InboxActivity.GetRawStringInt64(ctx, 701)
	require.NoError(t, err)
	targetActRaw, err := redis.InboxActivity.GetRawStringInt64(ctx, 702)
	require.NoError(t, err)
	assert.GreaterOrEqual(t, pkg.ParseInt64(callerActRaw), out.InboxUpdateAt)
	assert.GreaterOrEqual(t, pkg.ParseInt64(targetActRaw), out.InboxUpdateAt)
}

func TestPromoteMember_PermissionsIdempotenceAndErrorContracts(t *testing.T) {
	mr := test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(1))
	ctx := context.Background()

	now := domain.NowMillis()
	conv := conversation_models.ConversationPayload{
		ID:        8302,
		Type:      variables.ConversationTypeGroup,
		Title:     "Promote Rules Group",
		State:     variables.ConversationStateActive,
		Lang:      "fr",
		Settings:  conversation_models.DefaultConversationSettings(variables.ConversationTypeGroup),
		CreatedAt: now,
		UpdatedAt: now,
	}
	require.NoError(t, object_cache_service.SetConversationInObjectCache(ctx, conv))
	require.NoError(t, object_cache_service.SetMemberInObjectCache(ctx, member_models.MemberPayload{
		ID: 83021, ConversationID: conv.ID, UserID: 711, Role: variables.MemberRoleOwner,
		Settings: member_models.DefaultMemberSettings(conv.Type), JoinedAt: now, CreatedAt: now, UpdatedAt: now,
	}))
	require.NoError(t, object_cache_service.SetMemberInObjectCache(ctx, member_models.MemberPayload{
		ID: 83022, ConversationID: conv.ID, UserID: 712, Role: variables.MemberRoleAdmin,
		Settings: member_models.DefaultMemberSettings(conv.Type), JoinedAt: now, CreatedAt: now, UpdatedAt: now,
	}))
	require.NoError(t, object_cache_service.SetMemberInObjectCache(ctx, member_models.MemberPayload{
		ID: 83023, ConversationID: conv.ID, UserID: 713, Role: variables.MemberRoleNormal,
		Settings: member_models.DefaultMemberSettings(conv.Type), JoinedAt: now, CreatedAt: now, UpdatedAt: now,
	}))
	require.NoError(t, object_cache_service.SetMemberInObjectCache(ctx, member_models.MemberPayload{
		ID: 83024, ConversationID: conv.ID, UserID: 714, Role: variables.MemberRoleBanned,
		Settings: member_models.DefaultMemberSettings(conv.Type), JoinedAt: now, CreatedAt: now, UpdatedAt: now,
	}))

	t.Run("non-owner cannot promote", func(t *testing.T) {
		_, err := member_service.PromoteMember(ctx, 712, member_models.PromoteMemberInput{
			ConversationID: conv.ID,
			TargetUserID:   713,
		})
		appErr, ok := numan_error.AsAppError(err)
		require.True(t, ok)
		assert.Equal(t, http.StatusForbidden, appErr.HTTPStatus)
		assert.Equal(t, numan_error.CodeForbidden, appErr.Code)
	})

	t.Run("banned target returns 400", func(t *testing.T) {
		_, err := member_service.PromoteMember(ctx, 711, member_models.PromoteMemberInput{
			ConversationID: conv.ID,
			TargetUserID:   714,
		})
		appErr, ok := numan_error.AsAppError(err)
		require.True(t, ok)
		assert.Equal(t, http.StatusBadRequest, appErr.HTTPStatus)
		assert.Equal(t, numan_error.CodeInvalidPayload, appErr.Code)
	})

	t.Run("already admin is idempotent", func(t *testing.T) {
		out, err := member_service.PromoteMember(ctx, 711, member_models.PromoteMemberInput{
			ConversationID: conv.ID,
			TargetUserID:   712,
		})
		require.NoError(t, err)
		assert.Equal(t, int64(0), out.InboxUpdateAt)
	})

	t.Run("RPUSH failure propagates internal AppError without double wrap", func(t *testing.T) {
		mr.SetFailCmd("RPUSH", numan_error.New("simulated rpush failure"))
		t.Cleanup(func() { mr.SetFailCmd("RPUSH", nil) })

		_, err := member_service.PromoteMember(ctx, 711, member_models.PromoteMemberInput{
			ConversationID: conv.ID,
			TargetUserID:   713,
		})
		appErr, ok := numan_error.AsAppError(err)
		require.True(t, ok)
		assert.Equal(t, http.StatusInternalServerError, appErr.HTTPStatus)
		assert.Equal(t, numan_error.CodeInternalError, appErr.Code)
		innerAppErr, innerIsAppErr := numan_error.AsAppError(appErr.Unwrap())
		assert.Nil(t, innerAppErr)
		assert.False(t, innerIsAppErr, "expected no double-wrapped AppError")
	})
}
