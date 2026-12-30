package conversation_service_test

import (
	"context"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/conversation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/user_settings_models"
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

func TestCreateConversation_Direct_L1PipelineAndPermissions(t *testing.T) {
	test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(1))
	ctx := context.Background()

	const (
		callerID    = int64(5001)
		openUserID  = int64(5002)
		blockedID   = int64(5003)
		friendsOnly = int64(5004)
	)
	require.NoError(t, redis.UsersLite.SetObject(ctx, callerID, lite_models.UserLiteRequest{ID: callerID, Username: "alice"}))
	require.NoError(t, redis.UsersLite.SetObject(ctx, openUserID, lite_models.UserLiteRequest{ID: openUserID, Username: "bob", ConversationPermission: 0}))
	require.NoError(t, redis.UsersLite.SetObject(ctx, blockedID, lite_models.UserLiteRequest{ID: blockedID, Username: "blocked", ConversationPermission: 0}))
	require.NoError(t, redis.UsersLite.SetObject(ctx, friendsOnly, lite_models.UserLiteRequest{ID: friendsOnly, Username: "friends_only", ConversationPermission: 2}))

	require.NoError(t, redis.SpeedRelations.HSet(ctx, callerID, strconv.FormatInt(openUserID, 10), variables.RelationStateNone))
	require.NoError(t, redis.SpeedRelations.HSet(ctx, callerID, strconv.FormatInt(blockedID, 10), variables.RelationStateBlocked))
	require.NoError(t, redis.SpeedRelations.HSet(ctx, callerID, strconv.FormatInt(friendsOnly, 10), variables.RelationStateFollow))

	t.Run("success populates ObjectCache, ConvMeta, ConvParticipants, ConvMembers and InboxActivity", func(t *testing.T) {
		out, err := conversation_service.CreateConversation(ctx, callerID, conversation_models.CreateConversationInput{
			Type:           variables.ConversationTypeDirect,
			ParticipantIDs: []int64{openUserID},
		})
		require.NoError(t, err)
		require.Greater(t, out.ConversationID, int64(0))
		require.Greater(t, out.InboxUpdateAt, int64(0))

		// ObjectCache conversation & members
		conv, err := object_cache_service.GetConversationFromObjectCache(ctx, out.ConversationID)
		require.NoError(t, err)
		assert.Equal(t, variables.ConversationTypeDirect, conv.Type)

		mCaller, err := object_cache_service.GetMemberFromObjectCache(ctx, out.ConversationID, callerID)
		require.NoError(t, err)
		assert.Equal(t, variables.MemberRoleNormal, mCaller.Role)

		mTarget, err := object_cache_service.GetMemberFromObjectCache(ctx, out.ConversationID, openUserID)
		require.NoError(t, err)
		assert.Equal(t, variables.MemberRoleNormal, mTarget.Role)

		// SpeedCache ConvMeta + ConvParticipants + ConvMembers
		var convMeta lite_models.ConvLiteRequest
		require.NoError(t, redis.ConvMeta.GetObject(ctx, out.ConversationID, &convMeta))
		assert.Equal(t, out.ConversationID, convMeta.ID)

		parts, err := redis.ConvParticipants.SMembers(ctx, out.ConversationID)
		require.NoError(t, err)
		assert.ElementsMatch(t, []string{strconv.FormatInt(callerID, 10), strconv.FormatInt(openUserID, 10)}, parts)
	})

	t.Run("self-DM returns 400", func(t *testing.T) {
		_, err := conversation_service.CreateConversation(ctx, callerID, conversation_models.CreateConversationInput{
			Type:           variables.ConversationTypeDirect,
			ParticipantIDs: []int64{callerID},
		})
		assertConvServiceError(t, err, http.StatusBadRequest, numan_error.CodeInvalidPayload)
	})

	t.Run("blocked user returns 403", func(t *testing.T) {
		_, err := conversation_service.CreateConversation(ctx, callerID, conversation_models.CreateConversationInput{
			Type:           variables.ConversationTypeDirect,
			ParticipantIDs: []int64{blockedID},
		})
		assertConvServiceError(t, err, http.StatusForbidden, numan_error.CodeForbidden)
	})

	t.Run("friends-only privacy rejects non-friend with 403", func(t *testing.T) {
		_, err := conversation_service.CreateConversation(ctx, callerID, conversation_models.CreateConversationInput{
			Type:           variables.ConversationTypeDirect,
			ParticipantIDs: []int64{friendsOnly},
		})
		assertConvServiceError(t, err, http.StatusForbidden, numan_error.CodeForbidden)
	})
}

func TestCreateConversation_Group_BatchedResolutionFlushAndPermissions(t *testing.T) {
	test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(1))
	ctx := context.Background()
	defer time.Sleep(80 * time.Millisecond)

	const (
		callerID     = int64(6001)
		open1ID      = int64(6002)
		friendAddID  = int64(6003)
		inviteOnlyID = int64(6004)
		blockedID    = int64(6005)
		noDMUserID   = int64(6006)
		missingID    = int64(6099)
	)

	require.NoError(t, redis.UsersLite.SetObject(ctx, callerID, lite_models.UserLiteRequest{ID: callerID, Username: "owner_alice"}))
	require.NoError(t, redis.UsersLite.SetObject(ctx, open1ID, lite_models.UserLiteRequest{ID: open1ID, Username: "open_bob", ConversationPermission: 0, AddGroupPermission: 0}))
	require.NoError(t, redis.UsersLite.SetObject(ctx, friendAddID, lite_models.UserLiteRequest{ID: friendAddID, Username: "friend_carol", ConversationPermission: 2, AddGroupPermission: 1}))
	require.NoError(t, redis.UsersLite.SetObject(ctx, inviteOnlyID, lite_models.UserLiteRequest{ID: inviteOnlyID, Username: "invite_dave", ConversationPermission: 0, AddGroupPermission: 2}))
	require.NoError(t, object_cache_service.SetUserSettings(ctx, user_settings_models.UserSettingsPayload{UserID: inviteOnlyID}))
	require.NoError(t, redis.UsersLite.SetObject(ctx, blockedID, lite_models.UserLiteRequest{ID: blockedID, Username: "blocked_eve", ConversationPermission: 0, AddGroupPermission: 0}))
	require.NoError(t, redis.UsersLite.SetObject(ctx, noDMUserID, lite_models.UserLiteRequest{ID: noDMUserID, Username: "private_frank", ConversationPermission: 2, AddGroupPermission: 0}))

	require.NoError(t, redis.SpeedRelations.HSet(ctx, callerID, strconv.FormatInt(open1ID, 10), variables.RelationStateNone))
	require.NoError(t, redis.SpeedRelations.HSet(ctx, callerID, strconv.FormatInt(friendAddID, 10), variables.RelationStateFriend))
	require.NoError(t, redis.SpeedRelations.HSet(ctx, callerID, strconv.FormatInt(inviteOnlyID, 10), variables.RelationStateNone))
	require.NoError(t, redis.SpeedRelations.HSet(ctx, callerID, strconv.FormatInt(blockedID, 10), variables.RelationStateBlocked))
	require.NoError(t, redis.SpeedRelations.HSet(ctx, callerID, strconv.FormatInt(noDMUserID, 10), variables.RelationStateFollow))

	out, err := conversation_service.CreateConversation(ctx, callerID, conversation_models.CreateConversationInput{
		Type:           variables.ConversationTypeGroup,
		Title:          "  Core Squad  ",
		ParticipantIDs: []int64{callerID, open1ID, friendAddID, inviteOnlyID, blockedID, noDMUserID, missingID},
	})
	require.NoError(t, err)
	require.Greater(t, out.ConversationID, int64(0))
	require.Greater(t, out.InboxUpdateAt, int64(0))

	// Exact categorization of participants
	assert.Equal(t, []int64{open1ID, friendAddID}, out.AddedUserIDs)
	assert.Equal(t, []int64{inviteOnlyID}, out.InvitedUserIDs)
	assert.Len(t, out.MessageIDs, 1)
	assert.Len(t, out.ConversationIDs, 1)
	assert.Equal(t, []int64{blockedID, noDMUserID, missingID}, out.RejectedUserIDs)

	// ObjectCache has cleaned title + owner + direct-added members
	conv, err := object_cache_service.GetConversationFromObjectCache(ctx, out.ConversationID)
	require.NoError(t, err)
	assert.Equal(t, "Core Squad", conv.Title)
	assert.Equal(t, variables.ConversationTypeGroup, conv.Type)

	ownerMem, err := object_cache_service.GetMemberFromObjectCache(ctx, out.ConversationID, callerID)
	require.NoError(t, err)
	assert.Equal(t, variables.MemberRoleOwner, ownerMem.Role)

	for _, uid := range []int64{open1ID, friendAddID} {
		mem, errMem := object_cache_service.GetMemberFromObjectCache(ctx, out.ConversationID, uid)
		require.NoError(t, errMem)
		assert.Equal(t, variables.MemberRoleNormal, mem.Role)
	}

	// SpeedCache ConvMeta, ConvParticipants, ConvMembers are all populated in the unified flush
	var convMeta lite_models.ConvLiteRequest
	require.NoError(t, redis.ConvMeta.GetObject(ctx, out.ConversationID, &convMeta))
	assert.Equal(t, out.ConversationID, convMeta.ID)
	assert.Equal(t, "Core Squad", convMeta.Title)

	parts, err := redis.ConvParticipants.SMembers(ctx, out.ConversationID)
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{
		strconv.FormatInt(callerID, 10),
		strconv.FormatInt(open1ID, 10),
		strconv.FormatInt(friendAddID, 10),
	}, parts)

	// Wait briefly for the single background goroutine to record sync ledger mutation
	require.Eventually(t, func() bool {
		ids, errSync := cache_service.GetModifiedConversationIDs(ctx, open1ID, 0)
		if errSync != nil {
			return false
		}
		for _, id := range ids {
			if id == out.ConversationID {
				return true
			}
		}
		return false
	}, 500*time.Millisecond, 10*time.Millisecond)
}
