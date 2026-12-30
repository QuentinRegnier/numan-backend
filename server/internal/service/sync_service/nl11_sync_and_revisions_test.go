package sync_service_test

import (
	"context"
	"database/sql/driver"
	"fmt"
	"strings"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/auth_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/conversation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/member_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/message_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/sync_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/user_settings_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/sync_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func seedSyncMessagesFixture(tb testing.TB, ctx context.Context, convID, callerID int64, count int, sameMs bool) int64 {
	tb.Helper()
	baseMs := int64(1750000000000)

	require.NoError(tb, object_cache_service.SetMemberInObjectCache(ctx, member_models.MemberPayload{
		ID:             9001,
		ConversationID: convID,
		UserID:         callerID,
		Role:           variables.MemberRoleNormal,
		JoinedAt:       baseMs - 10000,
	}))
	require.NoError(tb, object_cache_service.SetConversationInObjectCache(ctx, conversation_models.ConversationPayload{
		ID:    convID,
		Type:  variables.ConversationTypeGroup,
		Title: "NL-11 Sync Conv",
	}))

	msgs := make([]message_models.MessagePayload, 0, count)
	for i := 0; i < count; i++ {
		mid := int64(100000 + i + 1)
		ts := baseMs
		if !sameMs {
			ts = baseMs + int64(i*10)
		}
		msgs = append(msgs, message_models.MessagePayload{
			ID:             mid,
			ConversationID: convID,
			SenderID:       callerID,
			MessageType:    variables.MessageTypeText,
			Visibility:     true,
			Content:        fmt.Sprintf("msg-%d", mid),
			CreatedAt:      ts,
			UpdatedAt:      ts,
		})
		require.NoError(tb, redis.ConvMessageLedger.ZAdd(ctx, convID, float64(ts), mid))
	}
	require.NoError(tb, object_cache_service.SetMessagesInObjectCacheBatch(ctx, msgs))
	return baseMs
}

func TestNL11_SyncMessages_SameMsCompositeCursorAndConcurrentArrivals(t *testing.T) {
	_ = test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(2))
	ctx := context.Background()

	const convID int64 = 88001
	const callerID int64 = 77001

	// 25 messages sharing the EXACT SAME millisecond!
	baseMs := seedSyncMessagesFixture(t, ctx, convID, callerID, 25, true)

	seen := make(map[int64]bool, 30)
	var ordered []int64
	cursor := sync_models.SyncMessageCursor{}
	pages := 0

	for {
		pages++
		out, err := sync_service.SyncMessages(ctx, callerID, sync_models.SyncMessagesInput{
			ConversationID: convID,
			SinceMs:        baseMs - 1,
			Limit:          10,
			Cursor:         cursor,
		})
		require.NoError(t, err)
		for _, m := range out.Messages {
			assert.False(t, seen[m.ID], "duplicate message ID %d on page %d", m.ID, pages)
			seen[m.ID] = true
			ordered = append(ordered, m.ID)
		}

		// Simulate concurrent new message arriving mid-pagination (after page 1)
		if pages == 1 {
			newID := int64(100999)
			newTs := baseMs + 50
			require.NoError(t, object_cache_service.SetMessagesInObjectCacheBatch(ctx, []message_models.MessagePayload{
				{
					ID:             newID,
					ConversationID: convID,
					SenderID:       callerID,
					MessageType:    variables.MessageTypeText,
					Visibility:     true,
					Content:        "concurrent-arrival",
					CreatedAt:      newTs,
					UpdatedAt:      newTs,
				},
			}))
			require.NoError(t, redis.ConvMessageLedger.ZAdd(ctx, convID, float64(newTs), newID))
		}

		if !out.HasMore {
			break
		}
		require.True(t, out.NextCursor.Valid)
		cursor = out.NextCursor
		require.LessOrEqual(t, pages, 5, "pagination must terminate cleanly")
	}

	// All 25 same-ms messages + 1 mid-pagination arrival = 26 unique messages, ZERO duplicates, ZERO skips
	assert.Len(t, ordered, 26)
	assert.True(t, seen[100999], "mid-pagination arrival must be captured cleanly")
	for i := 1; i < 25; i++ {
		assert.Less(t, ordered[i-1], ordered[i], "same-ms messages must be strictly ordered by message_id ASC")
	}
}

func TestNL11_DomainRevisions_EvictionRecoveryAndMultiDeviceSync(t *testing.T) {
	_ = test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(3))
	ctx := context.Background()

	const uid int64 = 55101
	nowMs := domain.NowMillis()

	// Seed L1 user auth & settings
	require.NoError(t, cache_service.SetUserAuthInCache(ctx, auth_models.UserPayload{
		ID:        uid,
		Username:  "revuser",
		Email:     "rev@numan.app",
		UpdatedAt: nowMs,
	}))
	require.NoError(t, object_cache_service.SetUserSettings(ctx, user_settings_models.UserSettingsPayload{
		ID:        99101,
		UserID:    uid,
		UpdatedAt: nowMs,
	}))

	// Mock PG durable revisions: profile_rev=7, settings_rev=4, permissions_rev=2, interactions_rev=11
	test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
		switch {
		case strings.Contains(query, "func_get_user_domain_revisions"):
			return test.NewMockRows(
				[]string{"profile_rev", "settings_rev", "permissions_rev", "interactions_rev", "updated_at"},
				[][]driver.Value{{int64(7), int64(4), int64(2), int64(11), nowMs}},
			), nil
		case strings.Contains(query, "func_bump_user_domain_revision"):
			return test.NewMockRows([]string{"prev_rev", "new_rev"}, [][]driver.Value{{int64(7), int64(8)}}), nil
		case strings.Contains(query, "func_get_conv_domain_revisions"):
			return test.NewMockRows(
				[]string{"conv_meta_rev", "conv_members_rev", "preview_member_ids", "preview_rev", "deleted_at", "updated_at"},
				[][]driver.Value{{int64(5), int64(3), `{10,20,30}`, int64(2), nowMs, nowMs}},
			), nil
		default:
			return test.NewMockRows([]string{"ok"}, nil), nil
		}
	}, nil)

	// 1. After Redis eviction (empty L1), GetUserDomainRevisionsCascade rebuilds from PG (NEVER resets to 0!)
	revs := cache_service.GetUserDomainRevisionsCascade(ctx, uid)
	assert.Equal(t, int64(7), revs.ProfileRev)
	assert.Equal(t, int64(4), revs.SettingsRev)
	assert.Equal(t, int64(2), revs.PermissionsRev)
	assert.Equal(t, int64(11), revs.InteractionsRev)

	// 2. CAS L1 guard refuses stale lower revision (e.g. 3 < 7)
	afterStale, errCAS := redis.CASSetDomainRevisionL1(ctx, "user:55101", cache_service.DomainRevProfile, 3)
	require.NoError(t, errCAS)
	assert.Equal(t, int64(7), afterStale, "stale L1 revision write MUST be rejected")

	// 3. Multi-device SyncIdentity: client already has rev (7,4,2,11) -> nothing retransmitted
	outUpToDate, errSync1 := sync_service.SyncIdentity(ctx, uid, sync_models.SyncIdentityInput{
		Revisions: sync_models.DomainRevisionsSnapshot{
			ProfileRev: 7, SettingsRev: 4, PermissionsRev: 2, InteractionsRev: 11, Provided: true,
		},
	})
	require.NoError(t, errSync1)
	assert.False(t, outUpToDate.ProfileUpdated)
	assert.False(t, outUpToDate.SettingsUpdated)
	assert.False(t, outUpToDate.PermissionsUpdated)

	// 4. Another device/admin bumps profile_rev 7 -> 8 -> client immediately detects profile_updated=true ONLY
	prev, next := cache_service.BumpUserDomainRevision(ctx, uid, cache_service.DomainRevProfile, "admin")
	assert.Equal(t, int64(7), prev)
	assert.Equal(t, int64(8), next)

	outDelta, errSync2 := sync_service.SyncIdentity(ctx, uid, sync_models.SyncIdentityInput{
		Revisions: sync_models.DomainRevisionsSnapshot{
			ProfileRev: 7, SettingsRev: 4, PermissionsRev: 2, InteractionsRev: 11, Provided: true,
		},
	})
	require.NoError(t, errSync2)
	assert.True(t, outDelta.ProfileUpdated, "profile bump must trigger profile sync")
	assert.False(t, outDelta.SettingsUpdated, "settings untouched -> must NOT be retransmitted")
	assert.Equal(t, int64(8), outDelta.Revisions.ProfileRev)

	// 5. Deletion tombstone propagation in ConvDomainRevisions (never resurrected after eviction)
	convRevs := cache_service.GetConvDomainRevisionsCascade(ctx, 9988)
	assert.Equal(t, nowMs, convRevs.DeletedAt)
	assert.Equal(t, []int64{10, 20, 30}, convRevs.PreviewMemberIDs)
}

func BenchmarkNL11_SyncMessages_MultiLimit(b *testing.B) {
	_ = test.SetupTestRedisTB(b)
	require.NoError(b, pkg.InitSnowflake(4))
	ctx := context.Background()

	const convID int64 = 88999
	const callerID int64 = 77999
	baseMs := seedSyncMessagesFixture(b, ctx, convID, callerID, 300, false)

	for _, lim := range []int{10, 20, 50, 100} {
		b.Run(fmt.Sprintf("limit_%d_of_300", lim), func(b *testing.B) {
			in := sync_models.SyncMessagesInput{
				ConversationID: convID,
				SinceMs:        baseMs - 1,
				Limit:          lim,
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				out, err := sync_service.SyncMessages(ctx, callerID, in)
				if err != nil || len(out.Messages) != lim {
					b.Fatalf("unexpected sync result: len=%d err=%v", len(out.Messages), err)
				}
			}
		})
	}
}
