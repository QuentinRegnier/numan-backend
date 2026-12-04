package member_service_test

import (
	"context"
	"net/http"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/conversation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/member_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	repoRedis "github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/member_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func assertMemberServiceBadRequest(t *testing.T, err error) {
	t.Helper()
	require.Error(t, err)
	var appErr *numan_error.AppError
	require.ErrorAs(t, err, &appErr)
	assert.Equal(t, http.StatusBadRequest, appErr.HTTPStatus)
	assert.Equal(t, numan_error.CodeInvalidPayload, appErr.Code)
}

func TestMemberServices_InvalidPayloads_NoRedisSideEffects(t *testing.T) {
	_ = test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(1))
	ctx := context.Background()

	initialKeys, err := repoRedis.ScanKeys(ctx, "*", 200)
	require.NoError(t, err)

	_, err = member_service.AcceptCommunityRequest(ctx, 1, member_models.AcceptCommunityRequestInput{ConversationID: 0, TargetUserID: 2})
	assertMemberServiceBadRequest(t, err)

	_, err = member_service.RefuseCommunityRequest(ctx, 1, member_models.RefuseCommunityRequestInput{ConversationID: 1, TargetUserID: 0})
	assertMemberServiceBadRequest(t, err)

	_, err = member_service.BanMember(ctx, 1, member_models.BanMemberInput{ConversationID: 0, TargetUserID: 2})
	assertMemberServiceBadRequest(t, err)

	_, err = member_service.PromoteMember(ctx, 1, member_models.PromoteMemberInput{ConversationID: 1, TargetUserID: 0})
	assertMemberServiceBadRequest(t, err)

	_, err = member_service.DemoteMember(ctx, 1, member_models.DemoteMemberInput{ConversationID: 0, TargetUserID: 2})
	assertMemberServiceBadRequest(t, err)

	err = member_service.MuteMember(ctx, 1, member_models.MuteMemberInput{ConversationID: 1, TargetUserID: 2, RestrictedUntil: -5})
	assertMemberServiceBadRequest(t, err)

	_, err = member_service.UnbanMembers(ctx, 1, member_models.UnbanMembersInput{ConversationID: 1, TargetUserIDs: nil})
	assertMemberServiceBadRequest(t, err)

	_, err = member_service.UpdateMemberSettings(ctx, 1, member_models.UpdateMemberSettingsInput{ConversationID: 1, IsMuted: 9})
	assertMemberServiceBadRequest(t, err)

	_, err = member_service.GetBannedMembers(ctx, 1, member_models.GetBannedMembersInput{ConversationID: 0})
	assertMemberServiceBadRequest(t, err)

	_, err = member_service.GetCommunityRequests(ctx, 1, member_models.GetCommunityRequestsInput{ConversationID: 1, Limit: 101})
	assertMemberServiceBadRequest(t, err)

	_, err = member_service.GetMutedMembers(ctx, 1, member_models.GetMutedMembersInput{ConversationID: 1, Offset: -1})
	assertMemberServiceBadRequest(t, err)

	// Invalid callerID also rejected cleanly
	_, err = member_service.UpdateMemberSettings(ctx, 0, member_models.UpdateMemberSettingsInput{ConversationID: 1})
	assertMemberServiceBadRequest(t, err)

	finalKeys, err := repoRedis.ScanKeys(ctx, "*", 200)
	require.NoError(t, err)
	assert.ElementsMatch(t, initialKeys, finalKeys)

	queueKeys, err := repoRedis.ScanKeys(ctx, "request_cache:q:*", 200)
	require.NoError(t, err)
	assert.Empty(t, queueKeys)
}

func TestMemberServices_ErrorPaths_NoDoubleWrap(t *testing.T) {
	mr := test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(1))
	ctx := context.Background()

	convID := int64(8200)
	ownerID := int64(601)
	adminID := int64(602)
	normalID := int64(603)
	pendingID := int64(604)

	require.NoError(t, object_cache_service.SetConversationInObjectCache(ctx, conversation_models.ConversationPayload{
		ID:        convID,
		Type:      variables.ConversationTypeCommunityPub,
		Title:     "Member Error Test Comm",
		State:     variables.ConversationStateActive,
		Settings:  conversation_models.DefaultConversationSettings(variables.ConversationTypeCommunityPub),
		CreatedAt: domain.NowMillis(),
		UpdatedAt: domain.NowMillis(),
	}))

	seedMember := func(id, userID int64, role int) {
		require.NoError(t, object_cache_service.SetMemberInObjectCache(ctx, member_models.MemberPayload{
			ID:             id,
			ConversationID: convID,
			UserID:         userID,
			Role:           role,
			Settings:       member_models.DefaultMemberSettings(variables.ConversationTypeCommunityPub),
			JoinedAt:       domain.NowMillis(),
			CreatedAt:      domain.NowMillis(),
			UpdatedAt:      domain.NowMillis(),
		}))
	}
	seedMember(82001, ownerID, variables.MemberRoleOwner)
	seedMember(82002, adminID, variables.MemberRoleAdmin)
	seedMember(82003, normalID, variables.MemberRoleNormal)
	seedMember(82004, pendingID, variables.MemberRolePending)

	assertNoDoubleWrap := func(t *testing.T, err error, expectedStatus int, expectedCode string) {
		t.Helper()
		require.Error(t, err)
		appErr, ok := numan_error.AsAppError(err)
		require.True(t, ok)
		assert.Equal(t, expectedStatus, appErr.HTTPStatus)
		assert.Equal(t, expectedCode, appErr.Code)
		innerAppErr, innerIsAppErr := numan_error.AsAppError(appErr.Unwrap())
		assert.Nil(t, innerAppErr)
		assert.False(t, innerIsAppErr)
	}

	t.Run("UpdateMemberSettings propagates EnqueueDB error without double-wrapping", func(t *testing.T) {
		mr.SetFailCmd("RPUSH", numan_error.New("simulated rpush failure"))
		t.Cleanup(func() { mr.SetFailCmd("RPUSH", nil) })

		_, err := member_service.UpdateMemberSettings(ctx, normalID, member_models.UpdateMemberSettingsInput{
			ConversationID: convID,
			IsMuted:        1,
		})
		assertNoDoubleWrap(t, err, http.StatusInternalServerError, numan_error.CodeInternalError)
	})

	t.Run("PromoteMember propagates EnqueueDB error without double-wrapping", func(t *testing.T) {
		mr.SetFailCmd("RPUSH", numan_error.New("simulated rpush failure"))
		t.Cleanup(func() { mr.SetFailCmd("RPUSH", nil) })

		_, err := member_service.PromoteMember(ctx, ownerID, member_models.PromoteMemberInput{
			ConversationID: convID,
			TargetUserID:   normalID,
		})
		assertNoDoubleWrap(t, err, http.StatusInternalServerError, numan_error.CodeInternalError)
	})

	t.Run("DemoteMember propagates EnqueueDB error without double-wrapping", func(t *testing.T) {
		mr.SetFailCmd("RPUSH", numan_error.New("simulated rpush failure"))
		t.Cleanup(func() { mr.SetFailCmd("RPUSH", nil) })

		_, err := member_service.DemoteMember(ctx, ownerID, member_models.DemoteMemberInput{
			ConversationID: convID,
			TargetUserID:   adminID,
		})
		assertNoDoubleWrap(t, err, http.StatusInternalServerError, numan_error.CodeInternalError)
	})

	t.Run("RefuseCommunityRequest propagates EnqueueDB error without double-wrapping", func(t *testing.T) {
		mr.SetFailCmd("RPUSH", numan_error.New("simulated rpush failure"))
		t.Cleanup(func() { mr.SetFailCmd("RPUSH", nil) })

		_, err := member_service.RefuseCommunityRequest(ctx, ownerID, member_models.RefuseCommunityRequestInput{
			ConversationID: convID,
			TargetUserID:   pendingID,
		})
		assertNoDoubleWrap(t, err, http.StatusInternalServerError, numan_error.CodeInternalError)
	})

	t.Run("BanMember returns 400 without double-wrapping when target is not an active member", func(t *testing.T) {
		seedMember(82005, 605, variables.MemberRoleBanned)
		_, err := member_service.BanMember(ctx, ownerID, member_models.BanMemberInput{
			ConversationID: convID,
			TargetUserID:   605,
		})
		assertNoDoubleWrap(t, err, http.StatusBadRequest, numan_error.CodeInvalidPayload)
	})
}
