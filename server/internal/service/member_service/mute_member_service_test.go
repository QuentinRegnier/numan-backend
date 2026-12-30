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

func TestMuteMember_PublishesMutedInPublicCommEvent(t *testing.T) {
	_ = test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(1))
	ctx := context.Background()

	convID := int64(1001)
	adminCallerID := int64(2001)
	targetMemberID := int64(3001)

	// Conversation dans Object Cache
	require.NoError(t, object_cache_service.SetConversationInObjectCache(ctx, conversation_models.ConversationPayload{
		ID:   convID,
		Type: variables.ConversationTypeGroup,
		Settings: conversation_models.ConversationSettings{
			WritePermission: 0,
		},
	}))

	// Membre Admin dans Object Cache
	require.NoError(t, object_cache_service.SetMemberInObjectCache(ctx, member_models.MemberPayload{
		ID:             1,
		ConversationID: convID,
		UserID:         adminCallerID,
		Role:           variables.MemberRoleAdmin,
	}))

	// Membre Cible dans Object Cache
	require.NoError(t, object_cache_service.SetMemberInObjectCache(ctx, member_models.MemberPayload{
		ID:             2,
		ConversationID: convID,
		UserID:         targetMemberID,
		Role:           variables.MemberRoleNormal,
	}))
	require.NoError(t, redis.ConvParticipants.SAdd(ctx, convID, adminCallerID, targetMemberID))

	// Application d'un mute de 2 heures
	beforeMs := domain.NowMillis() - 1
	restrictedUntil := domain.TimeToMillis(domain.NowTime().Add(2 * time.Hour))
	errMute := member_service.MuteMember(ctx, adminCallerID, member_models.MuteMemberInput{
		ConversationID:  convID,
		TargetUserID:    targetMemberID,
		RestrictedUntil: restrictedUntil,
	})
	require.NoError(t, errMute)

	// Vérifie que l'événement de mute dans un salon public (-0.10) a été publié dans la file
	rawEvt, errPop := redis.WorkerQueue.LPop(ctx, variables.WorkerQueueTrustScore)
	require.NoError(t, errPop)
	assert.Contains(t, rawEvt, variables.TrustTriggerMutedInPublicComm)
	assert.Contains(t, rawEvt, "3001")

	// Vérifie la mise à jour Object Cache L1 et Speed Cache ConvMembers
	updatedObj, errObj := object_cache_service.GetMemberFromObjectCache(ctx, convID, targetMemberID)
	require.NoError(t, errObj)
	assert.Equal(t, restrictedUntil, updatedObj.Settings.RestrictedUntil)

	var updatedLite lite_models.MemberLiteRequest
	rawLite, foundLite, errLite := redis.ConvMembers.MGetCompositeInt64(ctx, convID, []int64{targetMemberID})
	require.NoError(t, errLite)
	require.Len(t, foundLite, 1)
	require.True(t, foundLite[0])
	require.NoError(t, redis.UnmarshalMsgPackString(rawLite[0], &updatedLite))
	assert.Equal(t, restrictedUntil, updatedLite.Settings.RestrictedUntil)

	// Vérifie que le membre reste dans ConvParticipants
	isMember, errPart := redis.ConvParticipants.SIsMember(ctx, convID, targetMemberID)
	require.NoError(t, errPart)
	assert.True(t, isMember)

	// Vérifie que le Sync Ledger est enregistré de manière asynchrone pour les participants
	require.Eventually(t, func() bool {
		ids, err := cache_service.GetModifiedConversationIDs(ctx, targetMemberID, beforeMs)
		return err == nil && len(ids) == 1 && ids[0] == convID
	}, 2*time.Second, 10*time.Millisecond)
}

func TestMuteMember_UnmuteAndPermissions(t *testing.T) {
	_ = test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(1))
	ctx := context.Background()

	convID := int64(1002)
	ownerID := int64(2002)
	adminID := int64(2003)
	memberID := int64(3002)

	require.NoError(t, object_cache_service.SetConversationInObjectCache(ctx, conversation_models.ConversationPayload{
		ID:   convID,
		Type: variables.ConversationTypeCommunityPub,
		Settings: conversation_models.ConversationSettings{
			WritePermission: 0,
		},
	}))
	require.NoError(t, object_cache_service.SetMemberInObjectCache(ctx, member_models.MemberPayload{
		ID: 10, ConversationID: convID, UserID: ownerID, Role: variables.MemberRoleOwner,
	}))
	require.NoError(t, object_cache_service.SetMemberInObjectCache(ctx, member_models.MemberPayload{
		ID: 11, ConversationID: convID, UserID: adminID, Role: variables.MemberRoleAdmin,
	}))
	require.NoError(t, object_cache_service.SetMemberInObjectCache(ctx, member_models.MemberPayload{
		ID: 12, ConversationID: convID, UserID: memberID, Role: variables.MemberRoleNormal,
		Settings: member_models.MemberSettings{RestrictedUntil: domain.NowMillis() + 60_000},
	}))
	require.NoError(t, redis.ConvParticipants.SAdd(ctx, convID, ownerID, adminID, memberID))

	t.Run("unmute does not publish trust score event", func(t *testing.T) {
		beforeMs := domain.NowMillis() - 1
		err := member_service.MuteMember(ctx, ownerID, member_models.MuteMemberInput{
			ConversationID:  convID,
			TargetUserID:    memberID,
			RestrictedUntil: 0,
		})
		require.NoError(t, err)

		updated, errObj := object_cache_service.GetMemberFromObjectCache(ctx, convID, memberID)
		require.NoError(t, errObj)
		assert.Equal(t, int64(0), updated.Settings.RestrictedUntil)

		_, errPop := redis.WorkerQueue.LPop(ctx, variables.WorkerQueueTrustScore)
		assert.Error(t, errPop)

		require.Eventually(t, func() bool {
			ids, err := cache_service.GetModifiedConversationIDs(ctx, memberID, beforeMs)
			return err == nil && len(ids) == 1 && ids[0] == convID
		}, 2*time.Second, 10*time.Millisecond)
	})

	t.Run("hierarchy and role enforcement", func(t *testing.T) {
		err := member_service.MuteMember(ctx, memberID, member_models.MuteMemberInput{
			ConversationID: convID, TargetUserID: adminID, RestrictedUntil: 0,
		})
		appErr, ok := numan_error.AsAppError(err)
		require.True(t, ok)
		assert.Equal(t, http.StatusForbidden, appErr.HTTPStatus)

		err = member_service.MuteMember(ctx, adminID, member_models.MuteMemberInput{
			ConversationID: convID, TargetUserID: ownerID, RestrictedUntil: 0,
		})
		appErr, ok = numan_error.AsAppError(err)
		require.True(t, ok)
		assert.Equal(t, http.StatusForbidden, appErr.HTTPStatus)
	})

	t.Run("admins-only write permission rejects muting normal member", func(t *testing.T) {
		require.NoError(t, object_cache_service.SetConversationInObjectCache(ctx, conversation_models.ConversationPayload{
			ID:   convID,
			Type: variables.ConversationTypeCommunityPub,
			Settings: conversation_models.ConversationSettings{
				WritePermission: 1,
			},
		}))
		err := member_service.MuteMember(ctx, ownerID, member_models.MuteMemberInput{
			ConversationID: convID, TargetUserID: memberID, RestrictedUntil: 0,
		})
		appErr, ok := numan_error.AsAppError(err)
		require.True(t, ok)
		assert.Equal(t, http.StatusForbidden, appErr.HTTPStatus)
	})
}
