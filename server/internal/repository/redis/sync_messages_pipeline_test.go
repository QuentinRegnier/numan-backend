package redis_test

import (
	"context"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/conversation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/member_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/message_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	repoRedis "github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSyncMessagesPipeline_FallbackOnFakeRedis(t *testing.T) {
	_ = test.SetupTestRedis(t)
	ctx := context.Background()

	conv := conversation_models.ConversationPayload{ID: 70001, Type: variables.ConversationTypeCommunityPub}
	mem := member_models.MemberPayload{ID: 1, ConversationID: 70001, UserID: 1001, Role: variables.MemberRoleOwner}
	require.NoError(t, repoRedis.Conversations.SetObject(ctx, conv.ID, conv))
	require.NoError(t, repoRedis.Members.SetObjectCompositeInt64(ctx, conv.ID, mem.UserID, mem))
	require.NoError(t, repoRedis.ConvMessageLedger.ZAdd(ctx, conv.ID, 1000, "900001"))
	require.NoError(t, repoRedis.ConvMessageLedger.ZAdd(ctx, conv.ID, 2000, "900002"))
	require.NoError(t, repoRedis.ConvMessageLedger.ZAdd(ctx, conv.ID, 3000, "900003"))

	initRes := repoRedis.BatchGetSyncMessagesInit(ctx, conv.ID, mem.UserID, "(0", "+inf", 1000)
	require.NoError(t, initRes.LedgerErr)
	assert.True(t, initRes.MemberFound)
	assert.True(t, initRes.ConvFound)
	assert.Equal(t, []int64{900001, 900002, 900003}, initRes.ModifiedMessageIDs)

	m1 := message_models.MessagePayload{ID: 900001, ConversationID: 70001, SenderID: 1001, Content: "hello 1", Visibility: true}
	m3 := message_models.MessagePayload{ID: 900003, ConversationID: 70001, SenderID: 1002, Content: "hello 3", Visibility: false}
	require.NoError(t, repoRedis.Messages.SetObject(ctx, m1.ID, m1))
	require.NoError(t, repoRedis.Messages.SetObject(ctx, m3.ID, m3))

	var gotIDs []int64
	var gotFound []bool
	err := repoRedis.Messages.MGetInt64Packed(ctx, []int64{900001, 900002, 900003}, func(idx int, raw string, found bool) {
		gotFound = append(gotFound, found)
		if found {
			var mp message_models.MessagePayload
			require.NoError(t, repoRedis.DecodeMessagePayloadFast(raw, &mp))
			gotIDs = append(gotIDs, mp.ID)
		}
	})
	require.NoError(t, err)
	assert.Equal(t, []bool{true, false, true}, gotFound)
	assert.Equal(t, []int64{900001, 900003}, gotIDs)

	// Single-item path
	var singleFound bool
	var singleMsg message_models.MessagePayload
	require.NoError(t, repoRedis.Messages.MGetInt64Packed(ctx, []int64{900001}, func(idx int, raw string, found bool) {
		singleFound = found
		if found {
			require.NoError(t, repoRedis.DecodeMessagePayloadFast(raw, &singleMsg))
		}
	}))
	assert.True(t, singleFound)
	assert.Equal(t, int64(900001), singleMsg.ID)
}

func TestSyncMessagesPipeline_MultiTierAndClusterSafe(t *testing.T) {
	t.Run("multi_tier_split_core_and_objects", func(t *testing.T) {
		_, _, _ = test.SetupTestRedisMultiTier(t)
		ctx := context.Background()

		conv := conversation_models.ConversationPayload{ID: 70002, Type: variables.ConversationTypeGroup}
		mem := member_models.MemberPayload{ID: 2, ConversationID: 70002, UserID: 2002, Role: variables.MemberRoleNormal}
		require.NoError(t, repoRedis.Conversations.SetObject(ctx, conv.ID, conv))
		require.NoError(t, repoRedis.Members.SetObjectCompositeInt64(ctx, conv.ID, mem.UserID, mem))
		require.NoError(t, repoRedis.ConvMessageLedger.ZAdd(ctx, conv.ID, 5000, "910001"))

		initRes := repoRedis.BatchGetSyncMessagesInit(ctx, conv.ID, mem.UserID, "(0", "+inf", 1000)
		require.NoError(t, initRes.LedgerErr)
		assert.True(t, initRes.MemberFound)
		assert.True(t, initRes.ConvFound)
		assert.Equal(t, []int64{910001}, initRes.ModifiedMessageIDs)
	})

	t.Run("cluster_mode_falls_back_cleanly", func(t *testing.T) {
		_ = test.SetupTestRedisCluster(t)
		ctx := context.Background()

		m1 := message_models.MessagePayload{ID: 920001, ConversationID: 70003, SenderID: 1001, Content: "cluster 1", Visibility: true}
		m2 := message_models.MessagePayload{ID: 920002, ConversationID: 70003, SenderID: 1002, Content: "cluster 2", Visibility: true}
		require.NoError(t, repoRedis.Messages.SetObject(ctx, m1.ID, m1))
		require.NoError(t, repoRedis.Messages.SetObject(ctx, m2.ID, m2))

		foundCount := 0
		err := repoRedis.Messages.MGetInt64Packed(ctx, []int64{920001, 920002, 920099}, func(idx int, raw string, found bool) {
			if found {
				foundCount++
			}
		})
		require.NoError(t, err)
		assert.Equal(t, 2, foundCount)

		require.NoError(t, repoRedis.MessageReactionCounts.HSet(ctx, int64(920001), "❤️", "2"))
		require.NoError(t, repoRedis.MessageUserReactions.HSet(ctx, int64(920001), "1001", "❤️"))

		var gotUserReact string
		var gotEmoji, gotCount string
		usedOK, err := repoRedis.BatchGetMessageReactionsPacked(
			ctx,
			[]int64{920001, 920002},
			1001,
			func(idx int, r string) {
				if idx == 0 {
					gotUserReact = r
				}
			},
			func(idx int, emoji, cnt string) {
				if idx == 0 {
					gotEmoji, gotCount = emoji, cnt
				}
			},
		)
		require.NoError(t, err)
		assert.True(t, usedOK, "cluster mode must seamlessly fall back to cluster-safe Go pipeline")
		assert.Equal(t, "❤️", gotUserReact)
		assert.Equal(t, "❤️", gotEmoji)
		assert.Equal(t, "2", gotCount)
	})
}
