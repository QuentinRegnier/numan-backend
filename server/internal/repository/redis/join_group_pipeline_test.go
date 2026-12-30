package redis_test

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/conversation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/member_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	repoRedis "github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestExecJoinGroupCorePipeline_SingleTierAndIdempotency(t *testing.T) {
	_ = test.SetupTestRedis(t)
	ctx := context.Background()
	now := domain.NowMillis()

	const (
		convID     int64 = 71001
		userID     int64 = 81001
		memberID   int64 = 91001
		lastMsgID  int64 = 555001
		dateBucket       = "2026-12-26"
	)

	require.NoError(t, repoRedis.SpeedCommunity.SetObjectInt64(ctx, convID, lite_models.CommunityLiteRequest{
		ID:          convID,
		Name:        "Perf Comm",
		MemberCount: 42,
	}))

	conv := conversation_models.ConversationPayload{
		ID:            convID,
		Type:          variables.ConversationTypeCommunityPub,
		Title:         "Perf Comm",
		State:         variables.ConversationStateActive,
		Lang:          "fr",
		LastMessageID: lastMsgID,
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	mem := member_models.MemberPayload{
		ID:             memberID,
		ConversationID: convID,
		UserID:         userID,
		Role:           variables.MemberRoleNormal,
		Settings:       member_models.DefaultMemberSettings(conv.Type),
		JoinedAt:       now,
		CreatedAt:      now,
		UpdatedAt:      now,
	}
	memLite := lite_models.MemberLiteRequest{
		ConversationID: convID,
		UserID:         userID,
		Role:           variables.MemberRoleNormal,
		JoinedAt:       now,
	}
	var stackBuf [256]byte
	memLiteRaw := lite_models.AppendMemberLiteMsgPack(stackBuf[:0], &memLite)

	enqueueItem := repoRedis.EnqueueItem{
		ID:           memberID,
		PartitionKey: convID,
		Entity:       repoRedis.EntityMembers,
		Action:       repoRedis.ActionCreate,
		Data:         mem,
		Target:       repoRedis.TargetAll,
	}

	res, err := repoRedis.ExecJoinGroupCorePipeline(ctx, repoRedis.JoinGroupCorePipelineOpts{
		ConversationID:      convID,
		UserID:              userID,
		MemberLiteRaw:       memLiteRaw,
		AddParticipant:      true,
		LastMessageID:       lastMsgID,
		MaxInboxSize:        100,
		NowMs:               now,
		RecordPublicComm:    true,
		GrowthDateBucket:    dateBucket,
		GrowthTTL:           8 * 24 * time.Hour,
		FetchSpeedCommunity: true,
		Enqueue:             &enqueueItem,
		ObjectMemberData:    mem,
		ObjectConvData:      conv,
	})
	require.NoError(t, err)
	assert.NoError(t, res.EnqueueErr)
	assert.NoError(t, res.InboxErr)
	assert.NoError(t, res.SpeedCacheErr)
	assert.NoError(t, res.PublicCommErr)
	assert.NoError(t, res.GrowthErr)
	assert.NoError(t, res.InboxActivityErr)
	assert.NoError(t, res.ObjectMemberErr)
	assert.NoError(t, res.ObjectConvErr)
	assert.Equal(t, now, res.NowMs)
	assert.True(t, res.WroteObjectMember)
	assert.True(t, res.WroteObjectConv)
	assert.True(t, res.SpeedCommFound)
	assert.True(t, res.PublicCommAdded)
	assert.True(t, res.GrowthRecorded)

	// Verify all L1 states + queue depth == 1 (no duplicate enqueue on NOSCRIPT fallback!)
	isPart, err := repoRedis.ConvParticipants.SIsMember(ctx, convID, userID)
	require.NoError(t, err)
	assert.True(t, isPart)

	var gotMemLite lite_models.MemberLiteRequest
	require.NoError(t, repoRedis.ConvMembers.GetObjectCompositeInt64(ctx, convID, userID, &gotMemLite))
	assert.Equal(t, userID, gotMemLite.UserID)

	var gotObjMem member_models.MemberPayload
	require.NoError(t, repoRedis.Members.GetObjectCompositeInt64(ctx, convID, userID, &gotObjMem))
	assert.Equal(t, memberID, gotObjMem.ID)

	var gotObjConv conversation_models.ConversationPayload
	require.NoError(t, repoRedis.Conversations.GetObjectInt64(ctx, convID, &gotObjConv))
	assert.Equal(t, convID, gotObjConv.ID)

	inboxIDs, err := repoRedis.UserInbox.ZRevRange(ctx, userID, 0, -1)
	require.NoError(t, err)
	assert.Equal(t, []string{strconv.FormatInt(convID, 10)}, inboxIDs)

	growthVal, err := repoRedis.CommunityRecoGrowth.HGet(ctx, dateBucket, strconv.FormatInt(convID, 10))
	require.NoError(t, err)
	assert.Equal(t, "1", growthVal)

	depth, err := repoRedis.TotalQueueDepth(ctx)
	require.NoError(t, err)
	assert.Equal(t, int64(1), depth, "EnqueueDB must not be duplicated on script warmup")

	// Second call for same user/conv must be idempotent on growth counter
	res2, err := repoRedis.ExecJoinGroupCorePipeline(ctx, repoRedis.JoinGroupCorePipelineOpts{
		ConversationID:   convID,
		UserID:           userID,
		MemberLiteRaw:    memLiteRaw,
		AddParticipant:   true,
		LastMessageID:    lastMsgID,
		MaxInboxSize:     100,
		NowMs:            now + 1,
		RecordPublicComm: true,
		GrowthDateBucket: dateBucket,
		GrowthTTL:        8 * 24 * time.Hour,
	})
	require.NoError(t, err)
	assert.False(t, res2.PublicCommAdded)
	assert.False(t, res2.GrowthRecorded)

	growthVal2, err := repoRedis.CommunityRecoGrowth.HGet(ctx, dateBucket, strconv.FormatInt(convID, 10))
	require.NoError(t, err)
	assert.Equal(t, "1", growthVal2)
}

func TestExecJoinGroupCorePipeline_ClusterSafe(t *testing.T) {
	_ = test.SetupTestRedisCluster(t)
	ctx := context.Background()
	now := domain.NowMillis()

	const (
		convID     int64 = 72001
		userID     int64 = 82001
		memberID   int64 = 92001
		dateBucket       = "2026-12-26"
	)

	mem := member_models.MemberPayload{
		ID:             memberID,
		ConversationID: convID,
		UserID:         userID,
		Role:           variables.MemberRoleNormal,
		JoinedAt:       now,
		CreatedAt:      now,
		UpdatedAt:      now,
	}
	memLite := lite_models.MemberLiteRequest{
		ConversationID: convID,
		UserID:         userID,
		Role:           variables.MemberRoleNormal,
		JoinedAt:       now,
	}
	var stackBuf [256]byte
	memLiteRaw := lite_models.AppendMemberLiteMsgPack(stackBuf[:0], &memLite)
	enqueueItem := repoRedis.EnqueueItem{
		ID:           memberID,
		PartitionKey: convID,
		Entity:       repoRedis.EntityMembers,
		Action:       repoRedis.ActionCreate,
		Data:         mem,
		Target:       repoRedis.TargetAll,
	}

	res, err := repoRedis.ExecJoinGroupCorePipeline(ctx, repoRedis.JoinGroupCorePipelineOpts{
		ConversationID:   convID,
		UserID:           userID,
		MemberLiteRaw:    memLiteRaw,
		AddParticipant:   true,
		LastMessageID:    12345,
		MaxInboxSize:     100,
		NowMs:            now,
		RecordPublicComm: true,
		GrowthDateBucket: dateBucket,
		GrowthTTL:        8 * 24 * time.Hour,
		Enqueue:          &enqueueItem,
		ObjectMemberData: mem,
	})
	require.NoError(t, err)
	assert.NoError(t, res.EnqueueErr)
	assert.NoError(t, res.InboxErr)
	assert.NoError(t, res.SpeedCacheErr)
	assert.NoError(t, res.PublicCommErr)
	assert.NoError(t, res.GrowthErr)
	assert.True(t, res.PublicCommAdded)
	assert.True(t, res.GrowthRecorded)

	growthVal, err := repoRedis.CommunityRecoGrowth.HGet(ctx, dateBucket, strconv.FormatInt(convID, 10))
	require.NoError(t, err)
	assert.Equal(t, "1", growthVal)
}

func TestExecJoinGroupCorePipeline_MultiTierIsolation(t *testing.T) {
	_, _, _ = test.SetupTestRedisMultiTier(t)
	ctx := context.Background()
	now := domain.NowMillis()

	const (
		convID int64 = 73001
		userID int64 = 83001
	)

	mem := member_models.MemberPayload{
		ID:             93001,
		ConversationID: convID,
		UserID:         userID,
		Role:           variables.MemberRoleNormal,
		JoinedAt:       now,
		CreatedAt:      now,
		UpdatedAt:      now,
	}
	memLite := lite_models.MemberLiteRequest{
		ConversationID: convID,
		UserID:         userID,
		Role:           variables.MemberRoleNormal,
		JoinedAt:       now,
	}
	var stackBuf [256]byte
	memLiteRaw := lite_models.AppendMemberLiteMsgPack(stackBuf[:0], &memLite)

	res, err := repoRedis.ExecJoinGroupCorePipeline(ctx, repoRedis.JoinGroupCorePipelineOpts{
		ConversationID:   convID,
		UserID:           userID,
		MemberLiteRaw:    memLiteRaw,
		AddParticipant:   true,
		LastMessageID:    100,
		MaxInboxSize:     100,
		NowMs:            now,
		ObjectMemberData: mem,
		ObjectConvData:   conversation_models.ConversationPayload{ID: convID},
	})
	require.NoError(t, err)
	assert.False(t, res.WroteObjectMember, "Multi-tier mode must not write ObjectCache Members into CoreClient")
	assert.False(t, res.WroteObjectConv, "Multi-tier mode must not write ObjectCache Conversations into CoreClient")
}
