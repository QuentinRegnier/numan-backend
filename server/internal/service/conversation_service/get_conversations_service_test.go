package conversation_service_test

import (
	"context"
	"database/sql/driver"
	"encoding/json"
	"strings"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/conversation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/media_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/member_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/message_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/mongo"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/conversation_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo/integration/mtest"
)

func seedTestConvAndMemberL1(t *testing.T, ctx context.Context, conv conversation_models.ConversationPayload, mem member_models.MemberPayload) {
	t.Helper()
	require.NoError(t, object_cache_service.SetConversationInObjectCache(ctx, conv))
	require.NoError(t, object_cache_service.SetMemberInObjectCache(ctx, mem))
}

func TestGetConversations_BatchL1_OrderDuplicatesAndRoleFiltering(t *testing.T) {
	_ = test.SetupTestRedis(t)
	defer test.ResetCollections()
	ctx := context.Background()
	now := domain.NowMillis()
	callerID := int64(1001)

	convA := conversation_models.ConversationPayload{
		ID: 7101, Type: variables.ConversationTypeGroup, Title: "Alpha Group",
		State: variables.ConversationStateActive, CreatedAt: now, UpdatedAt: now,
	}
	memA := member_models.MemberPayload{
		ID: 8101, ConversationID: 7101, UserID: callerID, Role: variables.MemberRoleOwner,
		UnreadCount: 3, Settings: member_models.DefaultMemberSettings(convA.Type), JoinedAt: now, CreatedAt: now, UpdatedAt: now,
	}

	convB := conversation_models.ConversationPayload{
		ID: 7102, Type: variables.ConversationTypeCommunityPub, Title: "Beta Community",
		State: variables.ConversationStateActive, Lang: "fr", CreatedAt: now, UpdatedAt: now,
	}
	memB := member_models.MemberPayload{
		ID: 8102, ConversationID: 7102, UserID: callerID, Role: variables.MemberRoleNormal,
		UnreadCount: 7, Settings: member_models.DefaultMemberSettings(convB.Type), JoinedAt: now, CreatedAt: now, UpdatedAt: now,
	}

	// Banned conversation must be filtered out silently
	convBanned := conversation_models.ConversationPayload{
		ID: 7103, Type: variables.ConversationTypeGroup, Title: "Banned Group",
		State: variables.ConversationStateActive, CreatedAt: now, UpdatedAt: now,
	}
	memBanned := member_models.MemberPayload{
		ID: 8103, ConversationID: 7103, UserID: callerID, Role: variables.MemberRoleBanned,
		Settings: member_models.DefaultMemberSettings(convBanned.Type), JoinedAt: now, CreatedAt: now, UpdatedAt: now,
	}

	seedTestConvAndMemberL1(t, ctx, convA, memA)
	seedTestConvAndMemberL1(t, ctx, convB, memB)
	seedTestConvAndMemberL1(t, ctx, convBanned, memBanned)

	// Single-participant caller-only conversation exercises lossless early skip
	require.NoError(t, redis.ConvParticipants.SAdd(ctx, int64(7101), callerID))
	require.NoError(t, redis.ConvParticipants.SAdd(ctx, int64(7102), callerID))

	out, err := conversation_service.GetConversations(ctx, callerID, conversation_models.GetConversationsInput{
		ConversationIDs: []int64{7102, 7103, 7101, 7102},
	})
	require.NoError(t, err)
	require.Len(t, out.Conversations, 3)

	assert.Equal(t, int64(7102), out.Conversations[0].ConversationID)
	assert.Equal(t, "Beta Community", out.Conversations[0].Title)
	assert.Equal(t, 7, out.Conversations[0].UnreadCount)

	assert.Equal(t, int64(7101), out.Conversations[1].ConversationID)
	assert.Equal(t, "Alpha Group", out.Conversations[1].Title)
	assert.Equal(t, variables.MemberRoleOwner, out.Conversations[1].Role)
	assert.Equal(t, 3, out.Conversations[1].UnreadCount)

	// Duplicate preserved in exact order
	assert.Equal(t, int64(7102), out.Conversations[2].ConversationID)
}

func TestGetConversations_DirectMessageTitleAndPresence(t *testing.T) {
	_ = test.SetupTestRedis(t)
	defer test.ResetCollections()
	ctx := context.Background()
	now := domain.NowMillis()
	callerID := int64(2001)
	peerOnlineID := int64(2002)
	peerDeletedID := int64(2003)

	dm1 := conversation_models.ConversationPayload{
		ID: 7201, Type: variables.ConversationTypeDirect, Title: "",
		State: variables.ConversationStateActive, CreatedAt: now, UpdatedAt: now,
	}
	mem1 := member_models.MemberPayload{
		ID: 8201, ConversationID: 7201, UserID: callerID, Role: variables.MemberRoleNormal,
		Settings: member_models.DefaultMemberSettings(dm1.Type), JoinedAt: now, CreatedAt: now, UpdatedAt: now,
	}
	dm2 := conversation_models.ConversationPayload{
		ID: 7202, Type: variables.ConversationTypeDirect, Title: "",
		State: variables.ConversationStateActive, CreatedAt: now, UpdatedAt: now,
	}
	mem2 := member_models.MemberPayload{
		ID: 8202, ConversationID: 7202, UserID: callerID, Role: variables.MemberRoleNormal,
		Settings: member_models.DefaultMemberSettings(dm2.Type), JoinedAt: now, CreatedAt: now, UpdatedAt: now,
	}

	seedTestConvAndMemberL1(t, ctx, dm1, mem1)
	seedTestConvAndMemberL1(t, ctx, dm2, mem2)

	require.NoError(t, redis.ConvParticipants.SAdd(ctx, int64(7201), callerID, peerOnlineID))
	require.NoError(t, redis.ConvParticipants.SAdd(ctx, int64(7202), callerID, peerDeletedID))
	require.NoError(t, redis.UsersLite.SetObject(ctx, peerOnlineID, lite_models.UserLiteRequest{
		ID: peerOnlineID, Username: "alice_online", TrustScore: 0.9,
	}))
	require.NoError(t, redis.Presence.SetPrimitive(ctx, peerOnlineID, "1"))

	out, err := conversation_service.GetConversations(ctx, callerID, conversation_models.GetConversationsInput{
		ConversationIDs: []int64{7201, 7202},
	})
	require.NoError(t, err)
	require.Len(t, out.Conversations, 2)

	assert.Equal(t, "alice_online", out.Conversations[0].Title)
	assert.True(t, out.Conversations[0].IsOnline)

	assert.Equal(t, message_models.DeletedUserUsername, out.Conversations[1].Title)
	assert.False(t, out.Conversations[1].IsOnline)
}

func TestGetConversations_GroupAvatarRankingAndContextID(t *testing.T) {
	_ = test.SetupTestRedis(t)
	defer test.ResetCollections()
	ctx := context.Background()
	now := domain.NowMillis()
	callerID := int64(3001)
	ownerID := int64(3002)
	friendID := int64(3003)
	strangerID := int64(3004)
	convID := int64(7301)

	conv := conversation_models.ConversationPayload{
		ID: convID, Type: variables.ConversationTypeGroup, Title: "Ranked Group",
		State: variables.ConversationStateActive, CreatedAt: now, UpdatedAt: now,
	}
	callerMem := member_models.MemberPayload{
		ID: 8301, ConversationID: convID, UserID: callerID, Role: variables.MemberRoleNormal,
		Settings: member_models.DefaultMemberSettings(conv.Type), JoinedAt: now - 1000, CreatedAt: now, UpdatedAt: now,
	}
	seedTestConvAndMemberL1(t, ctx, conv, callerMem)

	require.NoError(t, redis.ConvParticipants.SAdd(ctx, convID, callerID, ownerID, friendID, strangerID))
	require.NoError(t, redis.ConvMembers.SetObjectCompositeInt64(ctx, convID, callerID, lite_models.MemberLiteRequest{
		ConversationID: convID, UserID: callerID, Role: variables.MemberRoleNormal, JoinedAt: now - 1000,
	}))
	require.NoError(t, redis.ConvMembers.SetObjectCompositeInt64(ctx, convID, ownerID, lite_models.MemberLiteRequest{
		ConversationID: convID, UserID: ownerID, Role: variables.MemberRoleOwner, JoinedAt: now - 5000,
	}))
	require.NoError(t, redis.ConvMembers.SetObjectCompositeInt64(ctx, convID, friendID, lite_models.MemberLiteRequest{
		ConversationID: convID, UserID: friendID, Role: variables.MemberRoleNormal, JoinedAt: now - 500,
	}))
	require.NoError(t, redis.ConvMembers.SetObjectCompositeInt64(ctx, convID, strangerID, lite_models.MemberLiteRequest{
		ConversationID: convID, UserID: strangerID, Role: variables.MemberRoleNormal, JoinedAt: now - 4000,
	}))

	// friendID is a friend (relation = 2), ownerID & strangerID = 0 -> non-owner caller must get [ownerID, friendID]
	require.NoError(t, redis.SpeedRelations.HSet(ctx, friendID, "3001", "2"))
	require.NoError(t, redis.SpeedRelations.HSet(ctx, ownerID, "3001", "0"))
	require.NoError(t, redis.SpeedRelations.HSet(ctx, strangerID, "3001", "0"))
	require.NoError(t, redis.SpeedRelations.HSet(ctx, callerID, "3001", "0"))

	require.NoError(t, redis.UsersLite.SetObject(ctx, ownerID, lite_models.UserLiteRequest{ID: ownerID, Username: "owner", ProfilePictureID: 9001}))
	require.NoError(t, redis.UsersLite.SetObject(ctx, friendID, lite_models.UserLiteRequest{ID: friendID, Username: "friend", ProfilePictureID: 9002}))
	require.NoError(t, redis.UsersLite.SetObject(ctx, strangerID, lite_models.UserLiteRequest{ID: strangerID, Username: "stranger", ProfilePictureID: 9003}))

	for _, mp := range []media_models.MediaPayload{
		{ID: 9001, OwnerID: ownerID, StoragePath: "avatars/9001.avif", Visibility: variables.MediaVisibilityPublic, CreatedAt: now, UpdatedAt: now},
		{ID: 9002, OwnerID: friendID, StoragePath: "avatars/9002.avif", Visibility: variables.MediaVisibilityPublic, CreatedAt: now, UpdatedAt: now},
		{ID: 9003, OwnerID: strangerID, StoragePath: "avatars/9003.avif", Visibility: variables.MediaVisibilityPublic, CreatedAt: now, UpdatedAt: now},
	} {
		require.NoError(t, object_cache_service.SetMediaInObjectCache(ctx, mp))
	}

	out, err := conversation_service.GetConversations(ctx, callerID, conversation_models.GetConversationsInput{
		ConversationIDs: []int64{convID},
	})
	require.NoError(t, err)
	require.Len(t, out.Conversations, 1)
	// NL-11 : Aperçu déterministe <= 4 membres (Role DESC -> JoinedAt ASC -> UserID ASC).
	// Les 3 membres dotés d'un avatar (owner=9001, stranger=9003, friend=9002) sont tous inclus dans l'ordre déterministe.
	require.Len(t, out.Conversations[0].Avatars, 3)
	assert.Equal(t, int64(9001), out.Conversations[0].Avatars[0].MediaID)
}

func TestGetConversations_L2MongoBatchFallbackWithSmartRecountAndL1Heal(t *testing.T) {
	_ = test.SetupTestRedis(t)
	defer test.ResetCollections()

	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))
	mt.Run("mongo_batch_with_recount_and_l1_heal", func(mt *mtest.T) {
		mongo.Members = test.NewMockCollection(mt, "members", nil)
		mongo.Conversations = test.NewMockCollection(mt, "conversations", nil)
		mongo.Messages = test.NewMockCollection(mt, "messages", nil)

		ctx := context.Background()
		oldTs := domain.NowMillis() - 60_000 // > 5s ago -> triggers smart recount!
		callerID := int64(4001)

		// 1. Members.Find response (NL-4: zero Messages.Aggregate recount)
		mt.AddMockResponses(
			mtest.CreateCursorResponse(0, "test.members", mtest.FirstBatch,
				bson.D{
					{Key: "id", Value: int64(8401)},
					{Key: "conversation_id", Value: int64(7401)},
					{Key: "user_id", Value: callerID},
					{Key: "role", Value: variables.MemberRoleOwner},
					{Key: "unread_count", Value: 2},
					{Key: "joined_at", Value: oldTs},
					{Key: "created_at", Value: oldTs},
					{Key: "updated_at", Value: oldTs},
				},
				bson.D{
					{Key: "id", Value: int64(8402)},
					{Key: "conversation_id", Value: int64(7402)},
					{Key: "user_id", Value: callerID},
					{Key: "role", Value: variables.MemberRoleNormal},
					{Key: "unread_count", Value: 0},
					{Key: "joined_at", Value: oldTs},
					{Key: "created_at", Value: oldTs},
					{Key: "updated_at", Value: oldTs},
				},
			),
			// 2. Conversations.Find response
			mtest.CreateCursorResponse(0, "test.conversations", mtest.FirstBatch,
				bson.D{
					{Key: "id", Value: int64(7401)},
					{Key: "type", Value: variables.ConversationTypeGroup},
					{Key: "title", Value: "Mongo Conv 1"},
					{Key: "state", Value: variables.ConversationStateActive},
					{Key: "created_at", Value: oldTs},
					{Key: "updated_at", Value: oldTs},
				},
				bson.D{
					{Key: "id", Value: int64(7402)},
					{Key: "type", Value: variables.ConversationTypeGroup},
					{Key: "title", Value: "Mongo Conv 2"},
					{Key: "state", Value: variables.ConversationStateActive},
					{Key: "created_at", Value: oldTs},
					{Key: "updated_at", Value: oldTs},
				},
			),
		)

		out, err := conversation_service.GetConversations(ctx, callerID, conversation_models.GetConversationsInput{
			ConversationIDs: []int64{7401, 7402},
		})
		require.NoError(mt, err)
		require.Len(mt, out.Conversations, 2)
		assert.Equal(mt, "Mongo Conv 1", out.Conversations[0].Title)
		assert.Equal(mt, 2, out.Conversations[0].UnreadCount)
		assert.Equal(mt, "Mongo Conv 2", out.Conversations[1].Title)
		assert.Equal(mt, 0, out.Conversations[1].UnreadCount)

		// Verify L1 Object Cache was healed for both conversations and members
		healedConv, errC := object_cache_service.GetConversationFromObjectCache(ctx, 7401)
		require.NoError(mt, errC)
		assert.Equal(mt, "Mongo Conv 1", healedConv.Title)
		healedMem, errM := object_cache_service.GetMemberFromObjectCache(ctx, 7402, callerID)
		require.NoError(mt, errM)
		assert.Equal(mt, int64(8402), healedMem.ID)
		assert.Equal(mt, 0, healedMem.UnreadCount)
	})
}

func TestGetConversations_L3PostgresBatchFallbackAndL1Heal(t *testing.T) {
	_ = test.SetupTestRedis(t)
	defer test.ResetCollections()
	mongo.Members = nil
	mongo.Conversations = nil
	mongo.Messages = nil

	ctx := context.Background()
	now := domain.NowMillis()
	callerID := int64(4501)

	conv1JSON, _ := json.Marshal(conversation_models.ConversationPayload{
		ID: 7451, Type: variables.ConversationTypeGroup, Title: "PG Conv 1", State: variables.ConversationStateActive, CreatedAt: now, UpdatedAt: now,
	})
	conv2JSON, _ := json.Marshal(conversation_models.ConversationPayload{
		ID: 7452, Type: variables.ConversationTypeGroup, Title: "PG Conv 2", State: variables.ConversationStateActive, CreatedAt: now, UpdatedAt: now,
	})

	memberCols := []string{"id", "conversation_id", "user_id", "role", "settings", "joined_at", "unread_count", "frozen_message_id", "last_read_message_id", "created_at", "updated_at"}
	convCols := []string{"conv_json"}

	test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
		if strings.Contains(query, "FROM messaging.members") {
			return test.NewMockRows(memberCols, [][]driver.Value{
				{int64(8451), int64(7451), callerID, int64(variables.MemberRoleOwner), `{}`, now, int64(4), nil, nil, now, now},
				{int64(8452), int64(7452), callerID, int64(variables.MemberRoleNormal), `{}`, now, int64(1), nil, nil, now, now},
			}), nil
		}
		if strings.Contains(query, "messaging.conv_json") {
			return test.NewMockRows(convCols, [][]driver.Value{
				{conv1JSON},
				{conv2JSON},
			}), nil
		}
		return test.NewMockRows(nil, nil), nil
	}, nil)

	out, err := conversation_service.GetConversations(ctx, callerID, conversation_models.GetConversationsInput{
		ConversationIDs: []int64{7451, 7452, 7453}, // 7453 not a member -> skipped
	})
	require.NoError(t, err)
	require.Len(t, out.Conversations, 2)
	assert.Equal(t, "PG Conv 1", out.Conversations[0].Title)
	assert.Equal(t, 4, out.Conversations[0].UnreadCount)
	assert.Equal(t, "PG Conv 2", out.Conversations[1].Title)

	healedConv, errC := object_cache_service.GetConversationFromObjectCache(ctx, 7452)
	require.NoError(t, errC)
	assert.Equal(t, "PG Conv 2", healedConv.Title)
	healedMem, errM := object_cache_service.GetMemberFromObjectCache(ctx, 7451, callerID)
	require.NoError(t, errM)
	assert.Equal(t, int64(8451), healedMem.ID)
}

func TestGetConversations_ClusterModeFallback(t *testing.T) {
	_ = test.SetupTestRedisCluster(t)
	defer test.ResetCollections()
	ctx := context.Background()
	now := domain.NowMillis()
	callerID := int64(5001)
	peerID := int64(5002)

	conv := conversation_models.ConversationPayload{
		ID: 7501, Type: variables.ConversationTypeDirect, Title: "",
		State: variables.ConversationStateActive, CreatedAt: now, UpdatedAt: now,
	}
	mem := member_models.MemberPayload{
		ID: 8501, ConversationID: 7501, UserID: callerID, Role: variables.MemberRoleNormal,
		Settings: member_models.DefaultMemberSettings(conv.Type), JoinedAt: now, CreatedAt: now, UpdatedAt: now,
	}
	seedTestConvAndMemberL1(t, ctx, conv, mem)
	require.NoError(t, redis.ConvParticipants.SAdd(ctx, int64(7501), callerID, peerID))
	require.NoError(t, redis.UsersLite.SetObject(ctx, peerID, lite_models.UserLiteRequest{ID: peerID, Username: "cluster_peer"}))

	out, err := conversation_service.GetConversations(ctx, callerID, conversation_models.GetConversationsInput{
		ConversationIDs: []int64{7501},
	})
	require.NoError(t, err)
	require.Len(t, out.Conversations, 1)
	assert.Equal(t, "cluster_peer", out.Conversations[0].Title)
}
