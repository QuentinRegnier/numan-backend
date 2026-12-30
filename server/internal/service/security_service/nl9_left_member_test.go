package security_service_test

import (
	"context"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/member_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/two_factor_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/mongo"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/security_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo/integration/mtest"
)

func TestNL9_PasskeyUsersSetCompletenessAndGDPRErasure(t *testing.T) {
	_ = test.SetupTestRedis(t)
	defer test.ResetCollections()
	ctx := context.Background()

	// 1. When PasskeyUsersSet is marked ready and user is NOT a member -> immediate empty slice (0 L2/L3)
	require.NoError(t, object_cache_service.MarkPasskeyUsersSetReady(ctx))
	pks, err := object_cache_service.GetUserPasskeysCascade(ctx, 9001)
	require.NoError(t, err)
	assert.Empty(t, pks)

	// 2. Adding a passkey adds userID to PasskeyUsersSet and caches cred:<credID>
	pk := two_factor_models.PasskeyPayload{
		ID:           501,
		UserID:       9002,
		CredentialID: "cred-abc-9002",
		DeviceName:   "iPhone 16",
		CreatedAt:    domain.NowMillis(),
		UpdatedAt:    domain.NowMillis(),
	}
	require.NoError(t, object_cache_service.SetPasskeyInObjectCache(ctx, pk))
	require.NoError(t, redis.Passkeys.SetObjectString(ctx, "user:9002", []two_factor_models.PasskeyPayload{pk}))

	isMember, err := redis.PasskeyUsersSet.SIsMember(ctx, "global", int64(9002))
	require.NoError(t, err)
	assert.True(t, isMember)

	// 3. GDPR erasure removes passkey:user:9002, passkey:cred:cred-abc-9002, AND PasskeyUsersSet membership
	require.NoError(t, cache_service.PurgeAllUserDataFromL1(ctx, 9002, "alice9002"))

	var tmpList []two_factor_models.PasskeyPayload
	errUserKey := redis.Passkeys.GetObjectString(ctx, "user:9002", &tmpList)
	assert.Error(t, errUserKey, "object_cache:passkey:user:9002 must be purged on GDPR erasure")

	var tmpCred two_factor_models.PasskeyPayload
	errCredKey := redis.Passkeys.GetObject(ctx, "cred:cred-abc-9002", &tmpCred)
	assert.Error(t, errCredKey, "object_cache:passkey:cred:<credID> must be purged on GDPR erasure")

	isMemberAfter, err := redis.PasskeyUsersSet.SIsMember(ctx, "global", int64(9002))
	require.NoError(t, err)
	assert.False(t, isMemberAfter, "user must be removed from passkey:users_with_passkeys on GDPR erasure")
}

func TestNL9_SpeedRelationsNeverStoresZeroAndUsesHDel(t *testing.T) {
	_ = test.SetupTestRedis(t)
	defer test.ResetCollections()
	ctx := context.Background()

	nowMs := domain.NowMillis()
	require.NoError(t, cache_service.MarkSpeedRelationsReady(ctx))

	// Absent entry in complete SpeedRelations => RelationStateNone without creating any "0" field
	state := cache_service.RelationValue(ctx, 2001, 1001)
	assert.Equal(t, variables.RelationStateNone, state)

	_, errHGet := redis.SpeedRelations.HGet(ctx, int64(2001), "1001")
	assert.Error(t, errHGet, "must never write '0' into SpeedRelations Hash")

	// Create Follow (1), then remove (0) => HDEL removes field completely
	require.NoError(t, cache_service.UpdateRelationState(ctx, 2001, 1001, variables.RelationStateFollow, nowMs))
	assert.Equal(t, variables.RelationStateFollow, cache_service.RelationValue(ctx, 2001, 1001))

	require.NoError(t, cache_service.UpdateRelationState(ctx, 2001, 1001, variables.RelationStateNone, nowMs+10))
	assert.Equal(t, variables.RelationStateNone, cache_service.RelationValue(ctx, 2001, 1001))

	_, errAfterDel := redis.SpeedRelations.HGet(ctx, int64(2001), "1001")
	assert.Error(t, errAfterDel, "unfollow must HDEL field from SpeedRelations, never HSET '0'")
}

func TestNL9_LeftMemberHierarchyAndL1HealFromL2(t *testing.T) {
	_ = test.SetupTestRedis(t)
	defer test.ResetCollections()
	ctx := context.Background()
	nowMs := domain.NowMillis()

	// 1. ConvParticipants ready + user absent -> immediate 403 without hitting L2/L3
	require.NoError(t, redis.SystemReadiness.SetPrimitive(ctx, "conv_participants", "1"))
	_, errAbsent := security_service.LeftMemberRoleCheck(ctx, 700, 101)
	require.Error(t, errAbsent)

	// 2. ConvParticipants present + ConvMembers L1 Core hit -> resolved without Members L1 or L2/L3
	require.NoError(t, redis.ConvParticipants.SAdd(ctx, int64(700), int64(102)))
	require.NoError(t, redis.ConvMembers.SetObject(ctx, "700:102", lite_models.MemberLiteRequest{
		ConversationID: 700,
		UserID:         102,
		Role:           variables.MemberRoleAdmin,
		JoinedAt:       nowMs,
	}))
	mRole, errRole := security_service.LeftMemberRoleCheck(ctx, 700, 102)
	require.NoError(t, errRole)
	assert.Equal(t, variables.MemberRoleAdmin, mRole.Role)

	// 3. L2 Mongo fallback heals Members L1 + ConvMembers + ConvParticipants
	mt := mtest.New(t, mtest.NewOptions().ClientType(mtest.Mock))
	mt.Run("LeftMemberRoleCheck heals L1 from L2 Mongo", func(mt *mtest.T) {
		require.NoError(mt, redis.SystemReadiness.DeleteObject(ctx, "conv_participants"))
		mongo.Members = test.NewMockCollection(mt, "members", nil)
		mt.AddMockResponses(mtest.CreateCursorResponse(0, "test.members", mtest.FirstBatch, bson.D{
			{Key: "id", Value: int64(8801)},
			{Key: "conversation_id", Value: int64(701)},
			{Key: "user_id", Value: int64(103)},
			{Key: "role", Value: int32(variables.MemberRoleNormal)},
			{Key: "joined_at", Value: nowMs},
		}))

		m, err := security_service.LeftMemberRoleCheck(ctx, 701, 103)
		require.NoError(mt, err)
		assert.Equal(mt, int64(8801), m.ID)

		// Verify Members ObjectCache, ConvMembers, and ConvParticipants were healed!
		healedObj, errObj := object_cache_service.GetMemberFromObjectCache(ctx, 701, 103)
		require.NoError(mt, errObj)
		assert.Equal(mt, int64(8801), healedObj.ID)

		var healedLite lite_models.MemberLiteRequest
		require.NoError(mt, redis.ConvMembers.GetObject(ctx, "701:103", &healedLite))
		assert.Equal(mt, variables.MemberRoleNormal, healedLite.Role)

		inPart, errPart := redis.ConvParticipants.SIsMember(ctx, int64(701), int64(103))
		require.NoError(mt, errPart)
		assert.True(mt, inPart)
	})

	// 4. GetMemberAnyRoleCascade returns banned member (role == -2) without adding to ConvParticipants
	mt.Run("GetMemberAnyRoleCascade loads banned member without polluting ConvParticipants", func(mt *mtest.T) {
		mongo.Members = test.NewMockCollection(mt, "members", nil)
		mt.AddMockResponses(mtest.CreateCursorResponse(0, "test.members", mtest.FirstBatch, bson.D{
			{Key: "id", Value: int64(8802)},
			{Key: "conversation_id", Value: int64(702)},
			{Key: "user_id", Value: int64(104)},
			{Key: "role", Value: int32(variables.MemberRoleBanned)},
			{Key: "joined_at", Value: nowMs},
		}))

		bannedMem, err := security_service.GetMemberAnyRoleCascade(ctx, 702, 104)
		require.NoError(mt, err)
		assert.Equal(mt, member_models.MemberPayload{
			ID:             8802,
			ConversationID: 702,
			UserID:         104,
			Role:           variables.MemberRoleBanned,
			JoinedAt:       nowMs,
		}.Role, bannedMem.Role)

		inPart, errPart := redis.ConvParticipants.SIsMember(ctx, int64(702), int64(104))
		require.NoError(mt, errPart)
		assert.False(mt, inPart, "banned member (-2) must NEVER be added to ConvParticipants")
	})
}
