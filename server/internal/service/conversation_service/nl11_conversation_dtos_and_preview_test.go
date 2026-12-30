package conversation_service_test

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/conversation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/member_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/conversation_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNL11_SpecializedMemberDTO_ZeroPrivateLeaks(t *testing.T) {
	_ = test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(5))
	ctx := context.Background()

	const convID int64 = 44101
	const callerID int64 = 1001
	const otherID int64 = 1002

	require.NoError(t, object_cache_service.SetConversationInObjectCache(ctx, conversation_models.ConversationPayload{
		ID:    convID,
		Type:  variables.ConversationTypeGroup,
		Title: "Privacy Test Group",
	}))
	require.NoError(t, object_cache_service.SetMemberInObjectCache(ctx, member_models.MemberPayload{
		ID:                501,
		ConversationID:    convID,
		UserID:            callerID,
		Role:              variables.MemberRoleOwner,
		UnreadCount:       0,
		LastReadMessageID: 111,
		JoinedAt:          1000,
	}))
	require.NoError(t, object_cache_service.SetMemberInObjectCache(ctx, member_models.MemberPayload{
		ID:                502,
		ConversationID:    convID,
		UserID:            otherID,
		Role:              variables.MemberRoleNormal,
		UnreadCount:       42,
		LastReadMessageID: 99999,
		Settings:          member_models.MemberSettings{Pinned: 1, IsMuted: 1},
		JoinedAt:          2000,
	}))
	require.NoError(t, redis.ConvParticipants.SAdd(ctx, convID, callerID, otherID))
	require.NoError(t, cache_service.UpdateUserLiteInSpeedCache(ctx, lite_models.UserLiteRequest{ID: callerID, Username: "alice", TrustScore: 0.99}))
	require.NoError(t, cache_service.UpdateUserLiteInSpeedCache(ctx, lite_models.UserLiteRequest{ID: otherID, Username: "bob", TrustScore: 0.15, BlameCount: 7}))

	out, err := conversation_service.GetConversationMembers(ctx, callerID, member_models.GetConversationMembersInput{
		ConversationID: convID,
		Limit:          30,
	})
	require.NoError(t, err)
	require.Len(t, out.Members, 2)

	raw, errMarshal := json.Marshal(out)
	require.NoError(t, errMarshal)
	jsonStr := string(raw)

	// Strictly verify ZERO private fields leak in JSON response
	assert.NotContains(t, jsonStr, "unread_count")
	assert.NotContains(t, jsonStr, "\"pinned\"")
	assert.NotContains(t, jsonStr, "is_muted")
	assert.NotContains(t, jsonStr, "last_read_message_id")
	assert.NotContains(t, jsonStr, "trust_score")
	assert.NotContains(t, jsonStr, "blame_count")
}

func TestNL11_AvatarPreviewDeterministicAndAvatarIDSkip(t *testing.T) {
	_ = test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(6))
	ctx := context.Background()

	const convNoAvatar int64 = 44201
	const convWithAvatar int64 = 44202
	const callerID int64 = 2001

	require.NoError(t, object_cache_service.SetConversationInObjectCache(ctx, conversation_models.ConversationPayload{
		ID:       convNoAvatar,
		Type:     variables.ConversationTypeGroup,
		Title:    "No Custom Avatar",
		AvatarID: 0,
	}))
	require.NoError(t, object_cache_service.SetConversationInObjectCache(ctx, conversation_models.ConversationPayload{
		ID:       convWithAvatar,
		Type:     variables.ConversationTypeGroup,
		Title:    "Custom Avatar Group",
		AvatarID: 888001,
	}))

	// Seed 6 members in convNoAvatar; deterministic order must pick top 4: Role DESC, JoinedAt ASC, UserID ASC
	members := []lite_models.MemberLiteRequest{
		{ConversationID: convNoAvatar, UserID: 2005, Role: variables.MemberRoleNormal, JoinedAt: 500},
		{ConversationID: convNoAvatar, UserID: 2002, Role: variables.MemberRoleAdmin, JoinedAt: 300},
		{ConversationID: convNoAvatar, UserID: 2001, Role: variables.MemberRoleOwner, JoinedAt: 100},
		{ConversationID: convNoAvatar, UserID: 2004, Role: variables.MemberRoleNormal, JoinedAt: 200},
		{ConversationID: convNoAvatar, UserID: 2003, Role: variables.MemberRoleNormal, JoinedAt: 200},
		{ConversationID: convNoAvatar, UserID: 2006, Role: variables.MemberRoleNormal, JoinedAt: 900},
	}
	for _, m := range members {
		require.NoError(t, cache_service.AddMemberToSpeedCache(ctx, m))
	}
	require.NoError(t, object_cache_service.SetMemberInObjectCache(ctx, member_models.MemberPayload{
		ID: 701, ConversationID: convNoAvatar, UserID: callerID, Role: variables.MemberRoleOwner, JoinedAt: 100,
	}))
	require.NoError(t, object_cache_service.SetMemberInObjectCache(ctx, member_models.MemberPayload{
		ID: 702, ConversationID: convWithAvatar, UserID: callerID, Role: variables.MemberRoleOwner, JoinedAt: 100,
	}))

	_, err := conversation_service.GetConversations(ctx, callerID, conversation_models.GetConversationsInput{
		ConversationIDs: []int64{convNoAvatar, convWithAvatar},
	})
	require.NoError(t, err)

	// Deterministic top 4: 2001 (Owner), 2002 (Admin), 2003 (Normal, joined 200, id 2003 < 2004), 2004 (Normal, joined 200)
	prev1, ok1 := cache_service.GetConvAvatarPreviewL1(ctx, convNoAvatar)
	require.True(t, ok1)
	assert.Equal(t, []int64{2001, 2002, 2003, 2004}, prev1)

	// convWithAvatar (AvatarID > 0) MUST NOT compute or cache any member preview!
	_, okCustom := cache_service.GetConvAvatarPreviewL1(ctx, convWithAvatar)
	assert.False(t, okCustom, "AvatarID > 0 must never compute member avatar preview")

	// Repeated call returns exact same stable selection
	_, err2 := conversation_service.GetConversations(ctx, callerID, conversation_models.GetConversationsInput{
		ConversationIDs: []int64{convNoAvatar},
	})
	require.NoError(t, err2)
	prev2, ok2 := cache_service.GetConvAvatarPreviewL1(ctx, convNoAvatar)
	require.True(t, ok2)
	assert.Equal(t, prev1, prev2)

	// Invalidation clears cached preview cleanly
	cache_service.InvalidateConvAvatarPreview(ctx, convNoAvatar)
	_, okAfterInv := cache_service.GetConvAvatarPreviewL1(ctx, convNoAvatar)
	assert.False(t, okAfterInv)
}

func BenchmarkNL11_GetConversationMembers_MultiLimitAndOffset(b *testing.B) {
	_ = test.SetupTestRedisTB(b)
	require.NoError(b, pkg.InitSnowflake(7))
	ctx := context.Background()

	const convID int64 = 44999
	const totalMembers = 500
	require.NoError(b, object_cache_service.SetConversationInObjectCache(ctx, conversation_models.ConversationPayload{
		ID:    convID,
		Type:  variables.ConversationTypeGroup,
		Title: "Benchmark Roster 500",
	}))
	partIDs := make([]any, totalMembers)
	for i := 0; i < totalMembers; i++ {
		uid := int64(30000 + i)
		partIDs[i] = uid
		require.NoError(b, object_cache_service.SetMemberInObjectCache(ctx, member_models.MemberPayload{
			ID: int64(90000 + i), ConversationID: convID, UserID: uid, Role: variables.MemberRoleNormal, JoinedAt: int64(1000 + i),
		}))
		require.NoError(b, cache_service.UpdateUserLiteInSpeedCache(ctx, lite_models.UserLiteRequest{
			ID: uid, Username: fmt.Sprintf("member_%d", uid),
		}))
	}
	require.NoError(b, redis.ConvParticipants.SAdd(ctx, convID, partIDs...))

	cases := []struct {
		name   string
		limit  int64
		offset int64
	}{
		{"limit_10_offset_0", 10, 0},
		{"limit_30_offset_0", 30, 0},
		{"limit_50_offset_0", 50, 0},
		{"limit_100_offset_0", 100, 0},
		{"limit_30_offset_300", 30, 300},
	}

	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			in := member_models.GetConversationMembersInput{
				ConversationID: convID,
				Limit:          tc.limit,
				Offset:         tc.offset,
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				out, err := conversation_service.GetConversationMembers(ctx, 30000, in)
				if err != nil || int64(len(out.Members)) != tc.limit {
					b.Fatalf("unexpected members len=%d err=%v", len(out.Members), err)
				}
			}
		})
	}
}
