package conversation_service_test

import (
	"context"
	"database/sql/driver"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/conversation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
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
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo/integration/mtest"
)

func TestGetConversationMembers_ValidationAndSecurity(t *testing.T) {
	ctx := context.Background()

	t.Run("invalid callerID and payload", func(t *testing.T) {
		_, err := conversation_service.GetConversationMembers(ctx, 0, member_models.GetConversationMembersInput{ConversationID: 1})
		appErr, ok := numan_error.AsAppError(err)
		require.True(t, ok)
		assert.Equal(t, http.StatusBadRequest, appErr.HTTPStatus)

		_, err = conversation_service.GetConversationMembers(ctx, 1001, member_models.GetConversationMembersInput{ConversationID: 0})
		appErr, ok = numan_error.AsAppError(err)
		require.True(t, ok)
		assert.Equal(t, http.StatusBadRequest, appErr.HTTPStatus)

		_, err = conversation_service.GetConversationMembers(ctx, 1001, member_models.GetConversationMembersInput{ConversationID: 1, Limit: 101})
		appErr, ok = numan_error.AsAppError(err)
		require.True(t, ok)
		assert.Equal(t, http.StatusBadRequest, appErr.HTTPStatus)
	})

	t.Run("banned caller in L1 gets 403 Forbidden", func(t *testing.T) {
		_ = test.SetupTestRedis(t)
		now := domain.NowMillis()
		conv := conversation_models.ConversationPayload{
			ID: 9101, Type: variables.ConversationTypeCommunityPub, Title: "Test", State: variables.ConversationStateActive, Lang: "fr", CreatedAt: now, UpdatedAt: now,
		}
		bannedCaller := member_models.MemberPayload{
			ID: 91011, ConversationID: 9101, UserID: 1001, Role: variables.MemberRoleBanned, JoinedAt: now, CreatedAt: now, UpdatedAt: now,
		}
		require.NoError(t, object_cache_service.SetConversationInObjectCache(ctx, conv))
		require.NoError(t, object_cache_service.SetMemberInObjectCache(ctx, bannedCaller))

		_, err := conversation_service.GetConversationMembers(ctx, 1001, member_models.GetConversationMembersInput{ConversationID: 9101, Limit: 10})
		appErr, ok := numan_error.AsAppError(err)
		require.True(t, ok)
		assert.Equal(t, http.StatusForbidden, appErr.HTTPStatus)
	})

	t.Run("missing conversation returns 404 after caller membership passes", func(t *testing.T) {
		_ = test.SetupTestRedis(t)
		defer test.ResetCollections()
		now := domain.NowMillis()
		caller := member_models.MemberPayload{
			ID: 91021, ConversationID: 9102, UserID: 1001, Role: variables.MemberRoleOwner, JoinedAt: now, CreatedAt: now, UpdatedAt: now,
		}
		require.NoError(t, object_cache_service.SetMemberInObjectCache(ctx, caller))
		test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
			return test.NewMockRows([]string{"id"}, nil), nil
		}, nil)

		_, err := conversation_service.GetConversationMembers(ctx, 1001, member_models.GetConversationMembersInput{ConversationID: 9102, Limit: 10})
		appErr, ok := numan_error.AsAppError(err)
		require.True(t, ok)
		assert.Equal(t, http.StatusNotFound, appErr.HTTPStatus)
	})
}

func TestGetConversationMembers_L1HitPaginationAndFiltering(t *testing.T) {
	ctx := context.Background()
	_ = test.SetupTestRedis(t)
	now := domain.NowMillis()
	convID := int64(9201)

	conv := conversation_models.ConversationPayload{
		ID: convID, Type: variables.ConversationTypeCommunityPub, Title: "Community", State: variables.ConversationStateActive, Lang: "fr", CreatedAt: now, UpdatedAt: now,
	}
	require.NoError(t, object_cache_service.SetConversationInObjectCache(ctx, conv))

	members := []member_models.MemberPayload{
		{ID: 1, ConversationID: convID, UserID: 1001, Role: variables.MemberRoleOwner, UnreadCount: 3, JoinedAt: now, CreatedAt: now, UpdatedAt: now},
		{ID: 2, ConversationID: convID, UserID: 1002, Role: variables.MemberRoleNormal, UnreadCount: 1, JoinedAt: now, CreatedAt: now, UpdatedAt: now},
		{ID: 3, ConversationID: convID, UserID: 1003, Role: variables.MemberRoleBanned, UnreadCount: 0, JoinedAt: now, CreatedAt: now, UpdatedAt: now},
		{ID: 4, ConversationID: convID, UserID: 1004, Role: variables.MemberRoleAdmin, UnreadCount: 5, JoinedAt: now, CreatedAt: now, UpdatedAt: now},
	}
	for _, m := range members {
		require.NoError(t, object_cache_service.SetMemberInObjectCache(ctx, m))
		require.NoError(t, redis.ConvParticipants.SAdd(ctx, convID, m.UserID))
		require.NoError(t, redis.UsersLite.SetObject(ctx, m.UserID, lite_models.UserLiteRequest{
			ID:               m.UserID,
			Username:         "user_" + string(rune('0'+m.UserID%10)),
			ProfilePictureID: 5000 + m.UserID,
		}))
	}
	require.NoError(t, cache_service.MarkUserOnline(ctx, 1002))

	// Page 1: limit=4, offset=0 -> sorted IDs [1001, 1002, 1003, 1004], 1003 banned filtered out
	out, err := conversation_service.GetConversationMembers(ctx, 1001, member_models.GetConversationMembersInput{
		ConversationID: convID, Limit: 4, Offset: 0,
	})
	require.NoError(t, err)
	assert.Equal(t, convID, out.ConversationID)
	require.Len(t, out.Members, 3)

	assert.Equal(t, int64(1001), out.Members[0].UserID)
	assert.Equal(t, "user_1", out.Members[0].Username)
	assert.Equal(t, int64(6001), out.Members[0].AvatarCommunityID)
	assert.False(t, out.Members[0].IsOnline)
	assert.Equal(t, variables.MemberRoleOwner, out.Members[0].Role)

	assert.Equal(t, int64(1002), out.Members[1].UserID)
	assert.True(t, out.Members[1].IsOnline)

	assert.Equal(t, int64(1004), out.Members[2].UserID)
	assert.Equal(t, variables.MemberRoleAdmin, out.Members[2].Role)

	// Out-of-bounds offset -> empty slice
	emptyOut, err := conversation_service.GetConversationMembers(ctx, 1001, member_models.GetConversationMembersInput{
		ConversationID: convID, Limit: 10, Offset: 10,
	})
	require.NoError(t, err)
	assert.Empty(t, emptyOut.Members)
}

func TestGetConversationMembers_L2MongoBatchAndVariadicParticipantsRehydrate(t *testing.T) {
	ctx := context.Background()
	_ = test.SetupTestRedis(t)
	defer test.ResetCollections()

	now := domain.NowMillis()
	stale := now - 60_000
	convID := int64(9301)

	conv := conversation_models.ConversationPayload{
		ID: convID, Type: variables.ConversationTypeCommunityPub, Title: "Mongo Batch Conv", State: variables.ConversationStateActive, Lang: "fr", CreatedAt: now, UpdatedAt: now,
	}
	caller := member_models.MemberPayload{
		ID: 93011, ConversationID: convID, UserID: 1001, Role: variables.MemberRoleOwner, UnreadCount: 2, JoinedAt: now, CreatedAt: now, UpdatedAt: now,
	}
	require.NoError(t, object_cache_service.SetConversationInObjectCache(ctx, conv))
	require.NoError(t, object_cache_service.SetMemberInObjectCache(ctx, caller))
	for _, uid := range []int64{1001, 1002, 1003} {
		require.NoError(t, redis.UsersLite.SetObject(ctx, uid, lite_models.UserLiteRequest{
			ID: uid, Username: "u_" + string(rune('0'+uid%10)), ProfilePictureID: 7000 + uid,
		}))
	}

	// ConvParticipants L1 intentionally empty -> Postgres returns 1001, 1002, 1003 and L1 is healed in 1 variadic SAdd
	test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
		if strings.Contains(query, "func_get_conversation_participant_ids") {
			return test.NewMockRows([]string{"user_id"}, [][]driver.Value{
				{int64(1003)},
				{int64(1001)},
				{int64(1002)},
			}), nil
		}
		return test.NewMockRows([]string{"id"}, nil), nil
	}, nil)

	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))
	mt.Run("L2 Mongo batch loads missing members directly without unread recount", func(mt *mtest.T) {
		mongo.Members = test.NewMockCollection(mt, "members", nil)
		mongo.Messages = test.NewMockCollection(mt, "messages", nil)

		mt.AddMockResponses(
			// 1. Batch Find for [1002, 1003] (1001 reused from callerMember! NL-4: zero Messages aggregate recount)
			mtest.CreateCursorResponse(0, "test.members", mtest.FirstBatch,
				bson.D{
					{Key: "id", Value: int64(93012)},
					{Key: "conversation_id", Value: convID},
					{Key: "user_id", Value: int64(1002)},
					{Key: "role", Value: int32(variables.MemberRoleNormal)},
					{Key: "unread_count", Value: int32(1)},
					{Key: "updated_at", Value: stale},
				},
				bson.D{
					{Key: "id", Value: int64(93013)},
					{Key: "conversation_id", Value: convID},
					{Key: "user_id", Value: int64(1003)},
					{Key: "role", Value: int32(variables.MemberRoleAdmin)},
					{Key: "unread_count", Value: int32(0)},
					{Key: "updated_at", Value: now},
				},
			),
		)

		out, err := conversation_service.GetConversationMembers(ctx, 1001, member_models.GetConversationMembersInput{
			ConversationID: convID, Limit: 10, Offset: 0,
		})
		require.NoError(mt, err)
		require.Len(mt, out.Members, 3)

		assert.Equal(mt, int64(1001), out.Members[0].UserID)
		assert.Equal(mt, variables.MemberRoleOwner, out.Members[0].Role)

		assert.Equal(mt, int64(1002), out.Members[1].UserID)
		assert.Equal(mt, variables.MemberRoleNormal, out.Members[1].Role)

		assert.Equal(mt, int64(1003), out.Members[2].UserID)
		assert.Equal(mt, variables.MemberRoleAdmin, out.Members[2].Role)

		// Verify ConvParticipants L1 was healed synchronously via variadic SAdd
		healedIDs, errS := redis.ConvParticipants.SMembers(ctx, convID)
		require.NoError(mt, errS)
		assert.Len(mt, healedIDs, 3)

		// Verify async L1 member rehydration populates object_cache:member
		require.Eventually(mt, func() bool {
			m, errGet := object_cache_service.GetMemberFromObjectCache(ctx, convID, 1002)
			return errGet == nil && m.ID == 93012 && m.UnreadCount == 1
		}, 2*time.Second, 10*time.Millisecond)
	})
}

func TestGetConversationMembers_L3PostgresBatchFallback(t *testing.T) {
	ctx := context.Background()
	_ = test.SetupTestRedis(t)
	defer test.ResetCollections()

	now := domain.NowMillis()
	convID := int64(9401)
	conv := conversation_models.ConversationPayload{
		ID: convID, Type: variables.ConversationTypeCommunityPub, Title: "PG Batch Conv", State: variables.ConversationStateActive, Lang: "fr", CreatedAt: now, UpdatedAt: now,
	}
	caller := member_models.MemberPayload{
		ID: 94011, ConversationID: convID, UserID: 1001, Role: variables.MemberRoleOwner, UnreadCount: 1, JoinedAt: now, CreatedAt: now, UpdatedAt: now,
	}
	require.NoError(t, object_cache_service.SetConversationInObjectCache(ctx, conv))
	require.NoError(t, object_cache_service.SetMemberInObjectCache(ctx, caller))
	require.NoError(t, redis.ConvParticipants.SAdd(ctx, convID, 1001, 1002, 1003))
	for _, uid := range []int64{1001, 1002, 1003} {
		require.NoError(t, redis.UsersLite.SetObject(ctx, uid, lite_models.UserLiteRequest{
			ID: uid, Username: "pg_" + string(rune('0'+uid%10)), ProfilePictureID: 8000 + uid,
		}))
	}

	// Mongo uninitialized -> forces direct L3 Postgres batch fallback
	mongo.Members = nil
	mongo.Messages = nil

	var batchQueryCount int
	test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
		if strings.Contains(query, "func_load_members_by_ids_batch") {
			batchQueryCount++
			return test.NewMockRows(
				[]string{"id", "conversation_id", "user_id", "role", "settings", "joined_at", "unread_count", "frozen_message_id", "last_read_message_id", "created_at", "updated_at"},
				[][]driver.Value{
					{int64(94012), convID, int64(1002), int64(variables.MemberRoleNormal), "{}", now, int64(4), nil, nil, now, now},
					{int64(94013), convID, int64(1003), int64(variables.MemberRoleAdmin), "{}", now, int64(9), nil, nil, now, now},
				},
			), nil
		}
		return test.NewMockRows([]string{"id"}, nil), nil
	}, nil)

	out, err := conversation_service.GetConversationMembers(ctx, 1001, member_models.GetConversationMembersInput{
		ConversationID: convID, Limit: 10, Offset: 0,
	})
	require.NoError(t, err)
	assert.Equal(t, 1, batchQueryCount, "expected exactly 1 batched SQL query for missing members")
	require.Len(t, out.Members, 3)
	assert.Equal(t, int64(1002), out.Members[1].UserID)
	assert.Equal(t, variables.MemberRoleNormal, out.Members[1].Role)
	assert.Equal(t, int64(1003), out.Members[2].UserID)
	assert.Equal(t, variables.MemberRoleAdmin, out.Members[2].Role)

	// Verify async L1 rehydration
	require.Eventually(t, func() bool {
		m, errGet := object_cache_service.GetMemberFromObjectCache(ctx, convID, 1003)
		return errGet == nil && m.ID == 94013 && m.UnreadCount == 9
	}, 2*time.Second, 10*time.Millisecond)
}
