package conversation_service_test

import (
	"context"
	"database/sql/driver"
	"net/http"
	"strconv"
	"sync/atomic"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/conversation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/media_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/member_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/mongo"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/conversation_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSuggestContacts_QueryDMExclusionsPrivacyPresenceAndBatchedFallback(t *testing.T) {
	ctx := context.Background()
	_ = test.SetupTestRedis(t)
	defer test.ResetCollections()
	mongo.Relations = nil
	mongo.Media = nil

	callerID := int64(1001)

	// Seed users matching prefix "mem"
	users := []lite_models.UserLiteRequest{
		{ID: 1001, Username: "member_self"},
		{ID: 1002, Username: "member_dm_existing", ShowOnlineStatus: true},
		{ID: 1003, Username: "member_blocked", ShowOnlineStatus: true},
		{ID: 1004, Username: "member_private_friends_only", ConversationPermission: 2},
		{ID: 1005, Username: "member_ok_online", ShowOnlineStatus: true, ProfilePictureID: 9005},
		{ID: 1006, Username: "member_ok_hidden_status", ShowOnlineStatus: false, ProfilePictureID: 9006},
		{ID: 1007, Username: "member_ok_friend", ConversationPermission: 2, ShowOnlineStatus: true},
	}
	for _, u := range users {
		require.NoError(t, cache_service.UpdateUserLiteInSpeedCache(ctx, u))
	}

	// Existing direct conversation (convID 5001) with user 1002 + group conversation (convID 5002) with user 1005
	require.NoError(t, redis.UserInbox.ZAdd(ctx, callerID, 100, "5001"))
	require.NoError(t, redis.UserInbox.ZAdd(ctx, callerID, 200, "5002"))
	require.NoError(t, redis.ConvMeta.SetObject(ctx, int64(5001), lite_models.ConvLiteRequest{ID: 5001, Type: variables.ConversationTypeDirect}))
	require.NoError(t, redis.ConvMeta.SetObject(ctx, int64(5002), lite_models.ConvLiteRequest{ID: 5002, Type: variables.ConversationTypeGroup}))
	require.NoError(t, redis.ConvParticipants.SAdd(ctx, int64(5001), callerID))
	require.NoError(t, redis.ConvParticipants.SAdd(ctx, int64(5001), int64(1002)))
	require.NoError(t, redis.ConvParticipants.SAdd(ctx, int64(5002), callerID))
	require.NoError(t, redis.ConvParticipants.SAdd(ctx, int64(5002), int64(1005)))

	// Mark 1005 and 1006 online in Presence cache (1006 has ShowOnlineStatus == false -> must stay false!)
	require.NoError(t, cache_service.MarkUserOnline(ctx, 1005))
	require.NoError(t, cache_service.MarkUserOnline(ctx, 1006))

	// Seed negative cache for media 9006 and valid public media for 9005
	require.NoError(t, object_cache_service.SetMediaInObjectCache(ctx, media_models.MediaPayload{
		ID:          9005,
		OwnerID:     1005,
		StoragePath: "avatars/1005.avif",
		Visibility:  variables.MediaVisibilityPublic,
		CreatedAt:   domain.NowMillis(),
		UpdatedAt:   domain.NowMillis(),
	}))
	require.NoError(t, object_cache_service.SetMediaNegativeCache(ctx, 9006))

	// Relations: seed 1003 (blocked) in L1; let 1004, 1005, 1006, 1007 miss L1 and resolve in 1 PG batch query!
	require.NoError(t, redis.SpeedRelations.HSet(ctx, callerID, strconv.FormatInt(1003, 10), variables.RelationStateBlocked))

	var pgCalls atomic.Int32
	test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
		pgCalls.Add(1)
		return test.NewMockRows(
			[]string{"primary_id", "state"},
			[][]driver.Value{
				{int64(1007), int64(variables.RelationStateFriend)},
			},
		), nil
	}, nil)

	out, err := conversation_service.SuggestContacts(ctx, callerID, conversation_models.SuggestInput{
		Query: "mem",
		Limit: 10,
	})
	require.NoError(t, err)
	assert.Equal(t, int32(1), pgCalls.Load(), "all L1 relation misses should resolve in 1 single batched PG query")

	// Lexicographical order of allowed users:
	// member_ok_friend (1007), member_ok_hidden_status (1006), member_ok_online (1005)
	// Excluded: 1001 (self), 1002 (existing DM), 1003 (blocked), 1004 (friends-only permission, relation=0)
	require.Len(t, out.Users, 3)
	assert.Equal(t, int64(1007), out.Users[0].User.ID)
	assert.False(t, out.Users[0].IsOnline)

	assert.Equal(t, int64(1006), out.Users[1].User.ID)
	assert.False(t, out.Users[1].IsOnline, "ShowOnlineStatus == false must force IsOnline=false")
	assert.Equal(t, int64(0), out.Users[1].Avatar.MediaID)

	assert.Equal(t, int64(1005), out.Users[2].User.ID)
	assert.True(t, out.Users[2].IsOnline)
}

func TestSuggestContacts_GroupSecurityAndExclusions(t *testing.T) {
	ctx := context.Background()
	_ = test.SetupTestRedis(t)
	defer test.ResetCollections()
	mongo.Relations = nil

	convID := int64(7777)
	ownerID := int64(2001)
	existingMemberID := int64(2002)
	candidateID := int64(2003)
	outsiderID := int64(2999)
	now := domain.NowMillis()

	require.NoError(t, object_cache_service.SetConversationInObjectCache(ctx, conversation_models.ConversationPayload{
		ID: convID, Type: variables.ConversationTypeGroup, State: variables.ConversationStateActive, CreatedAt: now, UpdatedAt: now,
	}))
	require.NoError(t, object_cache_service.SetMemberInObjectCache(ctx, member_models.MemberPayload{
		ID: 1, ConversationID: convID, UserID: ownerID, Role: variables.MemberRoleOwner,
		Settings: member_models.DefaultMemberSettings(variables.ConversationTypeGroup), JoinedAt: now, CreatedAt: now, UpdatedAt: now,
	}))
	require.NoError(t, object_cache_service.SetMemberInObjectCache(ctx, member_models.MemberPayload{
		ID: 2, ConversationID: convID, UserID: outsiderID, Role: variables.MemberRoleLeft,
		Settings: member_models.DefaultMemberSettings(variables.ConversationTypeGroup), JoinedAt: now, CreatedAt: now, UpdatedAt: now,
	}))
	require.NoError(t, redis.ConvParticipants.SAdd(ctx, convID, ownerID))
	require.NoError(t, redis.ConvParticipants.SAdd(ctx, convID, existingMemberID))

	require.NoError(t, cache_service.UpdateUserLiteInSpeedCache(ctx, lite_models.UserLiteRequest{ID: existingMemberID, Username: "grp_existing"}))
	require.NoError(t, cache_service.UpdateUserLiteInSpeedCache(ctx, lite_models.UserLiteRequest{ID: candidateID, Username: "grp_candidate"}))
	require.NoError(t, redis.SpeedRelations.HSet(ctx, ownerID, strconv.FormatInt(candidateID, 10), variables.RelationStateNone))

	// Outsider (Role = Left) must be rejected with 403 Forbidden
	_, err := conversation_service.SuggestContacts(ctx, outsiderID, conversation_models.SuggestInput{
		ConversationID: convID,
		Query:          "grp",
		Limit:          10,
	})
	var appErr *numan_error.AppError
	require.ErrorAs(t, err, &appErr)
	assert.Equal(t, http.StatusForbidden, appErr.HTTPStatus)

	// Owner gets only non-member grp_candidate (grp_existing is excluded)
	out, err := conversation_service.SuggestContacts(ctx, ownerID, conversation_models.SuggestInput{
		ConversationID: convID,
		Query:          "grp",
		Limit:          10,
	})
	require.NoError(t, err)
	require.Len(t, out.Users, 1)
	assert.Equal(t, candidateID, out.Users[0].User.ID)
}

func TestSuggestContacts_EmptyQuerySpeedAddablePath(t *testing.T) {
	ctx := context.Background()
	_ = test.SetupTestRedis(t)
	defer test.ResetCollections()
	mongo.Relations = nil

	callerID := int64(3001)
	require.NoError(t, redis.UsersLite.SetObjectInt64(ctx, 3002, lite_models.UserLiteRequest{ID: 3002, Username: "alice", ShowOnlineStatus: true}))
	require.NoError(t, redis.UsersLite.SetObjectInt64(ctx, 3003, lite_models.UserLiteRequest{ID: 3003, Username: "bob", ShowOnlineStatus: false}))
	require.NoError(t, redis.SpeedAddable.ZAddManyMembersWithTTL(ctx, callerID, 0, []string{"0_alice_3002", "1_bob_3003"}, 0))
	require.NoError(t, redis.BatchHSetRelationsForTarget(ctx, callerID, map[int64]int{
		3002: variables.RelationStateFriend,
		3003: variables.RelationStateFollow,
	}))
	require.NoError(t, cache_service.MarkUserOnline(ctx, 3002))

	out, err := conversation_service.SuggestContacts(ctx, callerID, conversation_models.SuggestInput{
		Limit: 10,
	})
	require.NoError(t, err)
	require.Len(t, out.Users, 2)
	assert.Equal(t, int64(3002), out.Users[0].User.ID)
	assert.True(t, out.Users[0].IsOnline)
	assert.Equal(t, int64(3003), out.Users[1].User.ID)
	assert.False(t, out.Users[1].IsOnline)
}
