package redis_test

import (
	"context"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/conversation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/member_models"
	infraRedis "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	repoRedis "github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLeaveConversationPipeline_SingleTier_MultiTier_And_Cluster(t *testing.T) {
	runScenario := func(t *testing.T, verifyMultiTierIsolation bool) {
		ctx := context.Background()
		now := domain.NowMillis()
		convID := int64(7701)
		userID := int64(402)

		conv := conversation_models.ConversationPayload{
			ID: convID, Type: variables.ConversationTypeCommunityPub, Title: "Pipeline Comm",
			State: variables.ConversationStateActive, Lang: "fr", PinSlot: 2,
			CreatedAt: now, UpdatedAt: now,
		}
		mem := member_models.MemberPayload{
			ID: 8802, ConversationID: convID, UserID: userID, Role: variables.MemberRoleNormal,
			JoinedAt: now, CreatedAt: now, UpdatedAt: now,
		}
		liteMem := lite_models.MemberLiteRequest{
			ConversationID: convID, UserID: userID, Role: variables.MemberRoleNormal, JoinedAt: now,
		}
		speedComm := lite_models.CommunityLiteRequest{ID: convID, Name: "Pipeline Comm", MemberCount: 5}

		require.NoError(t, repoRedis.Conversations.SetObject(ctx, convID, conv))
		require.NoError(t, repoRedis.Members.SetObjectCompositeInt64(ctx, convID, userID, mem))
		require.NoError(t, repoRedis.ConvParticipants.SAdd(ctx, convID, int64(401), userID))
		require.NoError(t, repoRedis.ConvMembers.SetObjectCompositeInt64(ctx, convID, userID, liteMem))
		require.NoError(t, repoRedis.SpeedCommunity.SetObject(ctx, convID, speedComm))
		require.NoError(t, repoRedis.UserInbox.ZAdd(ctx, userID, float64(now), "7701"))
		require.NoError(t, repoRedis.UserPublicComms.SAdd(ctx, userID, convID))

		readRes, err := repoRedis.BatchReadLeaveConversationL1(ctx, convID, userID)
		require.NoError(t, err)
		assert.True(t, readRes.MemberFound)
		assert.True(t, readRes.ConvFound)
		assert.Equal(t, int64(2), readRes.ActiveParticipants)
		assert.True(t, readRes.ConvMemberFound)
		assert.True(t, readRes.SpeedCommunityFound)

		mem.Role = variables.MemberRoleLeft
		mem.UpdatedAt = now + 10
		speedComm.MemberCount = 4

		writeRes := repoRedis.ExecLeaveConversationWritePipeline(ctx, repoRedis.LeaveConversationWriteParams{
			ConvID:               convID,
			UserID:               userID,
			NowMs:                now + 10,
			MemberData:           mem,
			IsPublicCommunity:    true,
			RecoCacheReady:       true,
			UpdateSpeedCommunity: true,
			SpeedCommunityData:   speedComm,
			EnqueueItems: []repoRedis.EnqueueItem{{
				ID: mem.ID, PartitionKey: convID, Entity: repoRedis.EntityMembers, Action: repoRedis.ActionUpdate, Data: mem, Target: repoRedis.TargetAll,
			}},
		})
		require.NoError(t, writeRes.EnqueueErr)
		assert.NoError(t, writeRes.MemberObjectErr)
		assert.NoError(t, writeRes.SpeedCacheErr)
		assert.NoError(t, writeRes.SpeedCommunityErr)
		assert.NoError(t, writeRes.PublicCommErr)

		// Verify state persisted across tiers
		var gotMem member_models.MemberPayload
		require.NoError(t, repoRedis.Members.GetObjectCompositeInt64(ctx, convID, userID, &gotMem))
		assert.Equal(t, variables.MemberRoleLeft, gotMem.Role)

		var gotSpeedComm lite_models.CommunityLiteRequest
		require.NoError(t, repoRedis.SpeedCommunity.GetObject(ctx, convID, &gotSpeedComm))
		assert.Equal(t, 4, gotSpeedComm.MemberCount)

		isMember, err := repoRedis.ConvParticipants.SIsMember(ctx, convID, userID)
		require.NoError(t, err)
		assert.False(t, isMember)

		depth, err := repoRedis.TotalQueueDepth(ctx)
		require.NoError(t, err)
		assert.GreaterOrEqual(t, depth, int64(1))

		if verifyMultiTierIsolation {
			// Member lives strictly on ObjectClient, NOT CoreClient
			assert.NoError(t, infraRedis.ObjectClient().Get(ctx, repoRedis.Members.KeyCompositeInt64(convID, userID)).Err())
			assert.Error(t, infraRedis.CoreClient().Get(ctx, repoRedis.Members.KeyCompositeInt64(convID, userID)).Err())
		}
	}

	t.Run("SingleTier", func(t *testing.T) {
		test.SetupTestRedis(t)
		runScenario(t, false)
	})

	t.Run("MultiTierIsolation", func(t *testing.T) {
		_, _, _ = test.SetupTestRedisMultiTier(t)
		require.True(t, infraRedis.HasDedicatedObjectPool())
		runScenario(t, true)
	})

	t.Run("RedisCluster", func(t *testing.T) {
		test.SetupTestRedisCluster(t)
		require.True(t, infraRedis.IsClusterClient(infraRedis.CoreClient()))
		runScenario(t, false)
	})
}
