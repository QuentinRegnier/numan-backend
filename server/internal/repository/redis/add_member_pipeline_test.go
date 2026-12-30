package redis_test

import (
	"context"
	"encoding/json"
	"strconv"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/member_models"
	infraRedis "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestExecAddMembersCommitPipeline_SingleAndBatch(t *testing.T) {
	test.SetupTestRedis(t)
	ctx := context.Background()
	now := domain.NowMillis()
	convID := int64(8801)
	callerID := int64(1001)
	bucket := time.Now().UTC().Format("2006-01-02")

	require.NoError(t, redis.SpeedCommunity.SetObject(ctx, convID, lite_models.CommunityLiteRequest{
		ID:          convID,
		Name:        "Test Comm",
		MemberCount: 5,
	}))

	// 1. Single-entry path
	m1 := member_models.MemberPayload{
		ID:             880101,
		ConversationID: convID,
		UserID:         2001,
		Role:           variables.MemberRoleNormal,
		JoinedAt:       now,
		CreatedAt:      now,
		UpdatedAt:      now,
	}
	l1 := lite_models.MemberLiteRequest{
		ConversationID: convID,
		UserID:         2001,
		Role:           variables.MemberRoleNormal,
		JoinedAt:       now,
	}
	res1 := redis.ExecAddMembersCommitPipeline(ctx, redis.AddMembersCommitParams{
		ConversationID:      convID,
		CallerID:            callerID,
		NowMs:               now,
		TouchCallerActivity: true,
		IsPublicCommunity:   true,
		GrowthDateBucket:    bucket,
		GrowthTTL:           8 * 24 * time.Hour,
		Entries: []redis.AddMemberCommitEntry{
			{MemberID: m1.ID, UserID: m1.UserID, MemberPayload: m1, MemberLite: l1},
		},
	})
	require.NoError(t, res1.ObjectCacheErr)
	require.NoError(t, res1.SpeedCacheErr)
	require.NoError(t, res1.EnqueueErr)
	require.NoError(t, res1.PublicCommIndexErr)
	require.NoError(t, res1.GrowthErr)
	require.NoError(t, res1.ActivityErr)
	require.NoError(t, res1.SpeedCommunityErr)
	require.True(t, res1.SpeedCommunityFound)

	var gotComm lite_models.CommunityLiteRequest
	require.NoError(t, redis.UnmarshalMsgPackString(res1.SpeedCommunityRaw, &gotComm))
	assert.Equal(t, 5, gotComm.MemberCount)

	var gotObj member_models.MemberPayload
	require.NoError(t, redis.Members.GetObjectCompositeInt64(ctx, convID, m1.UserID, &gotObj))
	assert.Equal(t, m1.ID, gotObj.ID)

	var gotLite lite_models.MemberLiteRequest
	require.NoError(t, redis.ConvMembers.GetObjectCompositeInt64(ctx, convID, m1.UserID, &gotLite))
	assert.Equal(t, m1.UserID, gotLite.UserID)

	isPart, err := redis.ConvParticipants.SIsMember(ctx, convID, m1.UserID)
	require.NoError(t, err)
	assert.True(t, isPart)

	growthVal, err := redis.CommunityRecoGrowth.HGet(ctx, bucket, strconv.FormatInt(convID, 10))
	require.NoError(t, err)
	assert.Equal(t, "1", growthVal)

	actVal, err := redis.InboxActivity.GetInt64(ctx, callerID)
	require.NoError(t, err)
	assert.Equal(t, now, actVal)

	// 2. Batch path with 1 duplicate (2001) + 1 new member (2002) -> growth must increment by +1 only (total=2)
	m2 := member_models.MemberPayload{
		ID:             880102,
		ConversationID: convID,
		UserID:         2002,
		Role:           variables.MemberRoleNormal,
		JoinedAt:       now + 10,
		CreatedAt:      now + 10,
		UpdatedAt:      now + 10,
	}
	l2 := lite_models.MemberLiteRequest{
		ConversationID: convID,
		UserID:         2002,
		Role:           variables.MemberRoleNormal,
		JoinedAt:       now + 10,
	}
	res2 := redis.ExecAddMembersCommitPipeline(ctx, redis.AddMembersCommitParams{
		ConversationID:      convID,
		CallerID:            callerID,
		NowMs:               now + 10,
		TouchCallerActivity: true,
		IsPublicCommunity:   true,
		GrowthDateBucket:    bucket,
		GrowthTTL:           8 * 24 * time.Hour,
		Entries: []redis.AddMemberCommitEntry{
			{MemberID: m1.ID, UserID: m1.UserID, MemberPayload: m1, MemberLite: l1},
			{MemberID: m2.ID, UserID: m2.UserID, MemberPayload: m2, MemberLite: l2},
		},
	})
	require.NoError(t, res2.ObjectCacheErr)
	require.NoError(t, res2.SpeedCacheErr)
	require.NoError(t, res2.EnqueueErr)
	require.NoError(t, res2.PublicCommIndexErr)
	require.NoError(t, res2.GrowthErr)
	require.NoError(t, res2.ActivityErr)

	growthVal, err = redis.CommunityRecoGrowth.HGet(ctx, bucket, strconv.FormatInt(convID, 10))
	require.NoError(t, err)
	assert.Equal(t, "2", growthVal)

	// Verify Write-Behind shard received all 3 events (1 from call 1 + 2 from call 2)
	foundEvents := 0
	for shard := 0; shard < redis.QueueShards; shard++ {
		items, errL := infraRedis.CoreClient().LRange(ctx, redis.QueueShardKey(shard), 0, -1).Result()
		if errL != nil || len(items) == 0 {
			continue
		}
		for _, raw := range items {
			var ev redis.AsyncEvent
			require.NoError(t, json.Unmarshal([]byte(raw), &ev))
			assert.Equal(t, redis.EntityMembers, ev.Type)
			assert.Equal(t, redis.ActionCreate, ev.Action)
			foundEvents++
		}
	}
	assert.Equal(t, 3, foundEvents)
}
