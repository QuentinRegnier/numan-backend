package redis_test

import (
	"context"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/conversation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/member_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	repoRedis "github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBatchSetMemberAndConversation(t *testing.T) {
	test.SetupTestRedis(t)
	ctx := context.Background()

	conv := conversation_models.ConversationPayload{ID: 8101, Type: 3, Title: "Pipeline Conv"}
	mem := member_models.MemberPayload{ID: 810101, ConversationID: 8101, UserID: 42, Role: 2}

	memErr, convErr := repoRedis.BatchSetMemberAndConversation(ctx, mem, 8101, 42, true, conv, true)
	require.NoError(t, memErr)
	require.NoError(t, convErr)

	var gotConv conversation_models.ConversationPayload
	require.NoError(t, repoRedis.Conversations.GetObjectInt64(ctx, 8101, &gotConv))
	assert.Equal(t, "Pipeline Conv", gotConv.Title)

	var gotMem member_models.MemberPayload
	require.NoError(t, repoRedis.Members.GetObjectCompositeInt64(ctx, 8101, 42, &gotMem))
	assert.Equal(t, int64(810101), gotMem.ID)
	assert.Equal(t, 2, gotMem.Role)
}

func TestExecConversationUpdateCommit(t *testing.T) {
	test.SetupTestRedis(t)
	ctx := context.Background()

	now := domain.NowMillis()
	conv := conversation_models.ConversationPayload{ID: 8102, Type: 3, Title: "Committed Title", UpdatedAt: now}
	meta := lite_models.ConvLiteRequest{ID: 8102, Type: 3, Title: "Committed Title"}

	objErr, metaErr, enqErr, actErr := repoRedis.ExecConversationUpdateCommit(
		ctx,
		conv.ID,
		conv,
		true,
		meta,
		conv.ID,
		conv.ID,
		repoRedis.EntityConversation,
		repoRedis.ActionUpdate,
		repoRedis.TargetAll,
		99,
		now,
	)
	require.NoError(t, objErr)
	require.NoError(t, metaErr)
	require.NoError(t, enqErr)
	require.NoError(t, actErr)

	var gotConv conversation_models.ConversationPayload
	require.NoError(t, repoRedis.Conversations.GetObjectInt64(ctx, conv.ID, &gotConv))
	assert.Equal(t, "Committed Title", gotConv.Title)

	var gotMeta lite_models.ConvLiteRequest
	require.NoError(t, repoRedis.ConvMeta.GetObjectInt64(ctx, conv.ID, &gotMeta))
	assert.Equal(t, "Committed Title", gotMeta.Title)

	depth, err := repoRedis.TotalQueueDepth(ctx)
	require.NoError(t, err)
	assert.GreaterOrEqual(t, depth, int64(1))

	actRaw, err := repoRedis.InboxActivity.GetRawStringInt64(ctx, 99)
	require.NoError(t, err)
	assert.NotEmpty(t, actRaw)
}

func TestRecordConversationSyncLedgerForParticipants(t *testing.T) {
	ctx := context.Background()

	t.Run("Standalone with extraUserIDs", func(t *testing.T) {
		test.SetupTestRedis(t)
		require.NoError(t, repoRedis.ConvParticipants.SAdd(ctx, int64(8201), int64(10), int64(20)))

		err := repoRedis.RecordConversationSyncLedgerForParticipants(ctx, 8201, 1700000000000, "8201", 30)
		require.NoError(t, err)

		for _, uid := range []int64{10, 20, 30} {
			ids, errRange := repoRedis.UserSyncLedger.ZRangeByScoreInt64(ctx, uid, "(0", "+inf", 10)
			require.NoError(t, errRange)
			assert.Equal(t, []string{"8201"}, ids)
		}
	})

	t.Run("Cluster fallback with extraUserIDs", func(t *testing.T) {
		test.SetupTestRedisCluster(t)
		require.NoError(t, repoRedis.ConvParticipants.SAdd(ctx, int64(8202), int64(11), int64(22)))

		err := repoRedis.RecordConversationSyncLedgerForParticipants(ctx, 8202, 1700000000001, "8202", 33)
		require.NoError(t, err)

		for _, uid := range []int64{11, 22, 33} {
			ids, errRange := repoRedis.UserSyncLedger.ZRangeByScoreInt64(ctx, uid, "(0", "+inf", 10)
			require.NoError(t, errRange)
			assert.Equal(t, []string{"8202"}, ids)
		}
	})
}

func TestExecPublishMultipleEventsToUsers(t *testing.T) {
	ctx := context.Background()

	t.Run("Standalone batch publish", func(t *testing.T) {
		test.SetupTestRedis(t)
		err := repoRedis.ExecPublishMultipleEventsToUsers(ctx, []repoRedis.UserPublishItem{
			{UserID: 10, Message: []byte(`{"event_type":"a"}`)},
			{UserID: 20, Message: []byte(`{"event_type":"b"}`)},
		})
		require.NoError(t, err)
	})

	t.Run("Cluster batch SPublish", func(t *testing.T) {
		srv := test.SetupTestRedisCluster(t)
		before := srv.SPublishCalls.Load()
		err := repoRedis.ExecPublishMultipleEventsToUsers(ctx, []repoRedis.UserPublishItem{
			{UserID: 10, Message: []byte(`{"event_type":"a"}`)},
			{UserID: 20, Message: []byte(`{"event_type":"b"}`)},
		})
		require.NoError(t, err)
		assert.GreaterOrEqual(t, srv.SPublishCalls.Load()-before, int64(2))
	})
}
