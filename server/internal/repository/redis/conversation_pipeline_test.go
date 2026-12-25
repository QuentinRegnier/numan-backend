package redis_test

import (
	"context"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type sampleConvObj struct {
	ID    int64  `msgpack:"id"`
	Title string `msgpack:"title"`
}

type sampleMemberObj struct {
	ConversationID int64 `msgpack:"c"`
	UserID         int64 `msgpack:"u"`
	Unread         int   `msgpack:"n"`
}

func TestConversationPipelinePrimitives(t *testing.T) {
	_ = test.SetupTestRedis(t)
	ctx := context.Background()

	// 1. KeyCompositeInt64 & SetObjectCompositeInt64 / GetObjectCompositeInt64
	assert.Equal(t, redis.Members.Prefix+":42:99", redis.Members.KeyCompositeInt64(42, 99))

	orig := sampleMemberObj{ConversationID: 42, UserID: 99, Unread: 3}
	require.NoError(t, redis.Members.SetObjectCompositeInt64(ctx, 42, 99, orig))

	var got sampleMemberObj
	require.NoError(t, redis.Members.GetObjectCompositeInt64(ctx, 42, 99, &got))
	assert.Equal(t, orig, got)

	// 2. MGetCompositeInt64 & MGetInt64Strings
	require.NoError(t, redis.ConvMembers.SetObjectCompositeInt64(ctx, 42, 10, sampleMemberObj{ConversationID: 42, UserID: 10, Unread: 1}))
	require.NoError(t, redis.ConvMembers.SetObjectCompositeInt64(ctx, 42, 20, sampleMemberObj{ConversationID: 42, UserID: 20, Unread: 2}))

	raws, found, err := redis.ConvMembers.MGetCompositeInt64(ctx, 42, []int64{10, 999, 20})
	require.NoError(t, err)
	require.Equal(t, []bool{true, false, true}, found)

	var m10, m20 sampleMemberObj
	require.NoError(t, redis.UnmarshalMsgPackString(raws[0], &m10))
	require.NoError(t, redis.UnmarshalMsgPackString(raws[2], &m20))
	assert.Equal(t, 1, m10.Unread)
	assert.Equal(t, 2, m20.Unread)

	// 3. BatchHGetRelations
	require.NoError(t, redis.SpeedRelations.HSet(ctx, int64(10), "77", 2))
	require.NoError(t, redis.SpeedRelations.HSet(ctx, int64(20), "77", 1))
	relRaws, relFound, err := redis.BatchHGetRelations(ctx, []int64{10, 30, 20}, 77)
	require.NoError(t, err)
	assert.Equal(t, []bool{true, false, true}, relFound)
	assert.Equal(t, "2", relRaws[0])
	assert.Equal(t, "1", relRaws[2])

	// 4. ExecSpeedCacheNewMessagePipeline (handles NOSCRIPT -> SCRIPT LOAD automatically)
	err = redis.ExecSpeedCacheNewMessagePipeline(ctx, 42, []int64{10, 20}, 1001, 100, 1700000000000, []redis.MemberSpeedCacheWrite{
		{ConversationID: 42, UserID: 20, Data: sampleMemberObj{ConversationID: 42, UserID: 20, Unread: 5}},
	})
	require.NoError(t, err)

	var updated20 sampleMemberObj
	require.NoError(t, redis.ConvMembers.GetObjectCompositeInt64(ctx, 42, 20, &updated20))
	assert.Equal(t, 5, updated20.Unread)

	// 5. ExecSetConversationAndMembersObjectPipeline
	require.NoError(t, redis.ExecSetConversationAndMembersObjectPipeline(ctx, 55, sampleConvObj{ID: 55, Title: "PipeConv"}, []redis.MemberSpeedCacheWrite{
		{ConversationID: 55, UserID: 1, Data: sampleMemberObj{ConversationID: 55, UserID: 1, Unread: 0}},
	}))
	var conv55 sampleConvObj
	require.NoError(t, redis.Conversations.GetObject(ctx, int64(55), &conv55))
	assert.Equal(t, "PipeConv", conv55.Title)

	// 6. ExecRehydrateConversationPipeline
	require.NoError(t, redis.ExecRehydrateConversationPipeline(ctx, 55, sampleConvObj{ID: 55, Title: "PipeConv"}, []redis.MemberSpeedCacheWrite{
		{ConversationID: 55, UserID: 1, Data: sampleMemberObj{ConversationID: 55, UserID: 1, Unread: 0}},
		{ConversationID: 55, UserID: 2, Data: sampleMemberObj{ConversationID: 55, UserID: 2, Unread: 0}},
	}, 2002, 100))

	card, err := redis.ConvParticipants.SCard(ctx, int64(55))
	require.NoError(t, err)
	assert.Equal(t, int64(2), card)

	// 7. ExecUpdateMemberSpeedCachePipeline
	require.NoError(t, redis.ExecUpdateMemberSpeedCachePipeline(ctx, 55, 1, sampleMemberObj{ConversationID: 55, UserID: 1, Unread: 7}, true, 1700000000123))
	var m55 sampleMemberObj
	require.NoError(t, redis.ConvMembers.GetObjectCompositeInt64(ctx, 55, 1, &m55))
	assert.Equal(t, 7, m55.Unread)
}
