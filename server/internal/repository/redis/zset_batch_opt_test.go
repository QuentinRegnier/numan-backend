package redis_test

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	repoRedis "github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestZAddWithCapBatch_GroupedStandaloneAndCluster(t *testing.T) {
	modes := []struct {
		name  string
		setup func(*testing.T) *test.FakeRedisServer
	}{
		{"Standalone", test.SetupTestRedis},
		{"Cluster", test.SetupTestRedisCluster},
	}

	for _, mode := range modes {
		t.Run(mode.name, func(t *testing.T) {
			_ = mode.setup(t)
			ctx := context.Background()

			// Empty & nil-collection filtering
			require.NoError(t, repoRedis.ZAddWithCapBatch(ctx, nil))
			require.NoError(t, repoRedis.ZAddWithCapBatch(ctx, []repoRedis.ZAddWithCapBatchItem{
				{Collection: nil, ID: "ignored", Score: 1, Member: "m", MaxSize: 5},
			}))

			// > 500 items sharing keys across collections (string, int64, int IDs)
			// Verifies grouping BEFORE chunking, tightest MaxSize cap, and TTL preservation.
			items := make([]repoRedis.ZAddWithCapBatchItem, 0, 620)
			for i := 1; i <= 600; i++ {
				items = append(items, repoRedis.ZAddWithCapBatchItem{
					Collection: repoRedis.RankedPosts,
					ID:         "strict:views:1",
					Score:      float64(i * 10),
					Member:     strconv.Itoa(i),
					MaxSize:    5,
				})
			}
			// Add mixed ID types (int64, int) and a tighter cap on NotificationsZSet
			for i := 1; i <= 10; i++ {
				items = append(items, repoRedis.ZAddWithCapBatchItem{
					Collection: repoRedis.NotificationsZSet,
					ID:         int64(9001),
					Score:      float64(1000 + i),
					Member:     strconv.Itoa(5000 + i),
					MaxSize:    4,
				})
			}
			items = append(items,
				repoRedis.ZAddWithCapBatchItem{
					Collection: repoRedis.TrendGlobalHourly,
					ID:         "1:2026122612",
					Score:      42.5,
					Member:     "777",
					MaxSize:    3,
				},
				repoRedis.ZAddWithCapBatchItem{
					Collection: repoRedis.NotificationsZSet,
					ID:         int(9002),
					Score:      99.0,
					Member:     "888",
					MaxSize:    3,
				},
			)

			require.NoError(t, repoRedis.ZAddWithCapBatch(ctx, items))

			topViews, err := repoRedis.RankedPosts.ZRevRange(ctx, "strict:views:1", 0, -1)
			require.NoError(t, err)
			assert.Equal(t, []string{"600", "599", "598", "597", "596"}, topViews)

			topNotifs, err := repoRedis.NotificationsZSet.ZRevRange(ctx, int64(9001), 0, -1)
			require.NoError(t, err)
			assert.Equal(t, []string{"5010", "5009", "5008", "5007"}, topNotifs)

			topHourly, err := repoRedis.TrendGlobalHourly.ZRevRange(ctx, "1:2026122612", 0, -1)
			require.NoError(t, err)
			assert.Equal(t, []string{"777"}, topHourly)

			topIntID, err := repoRedis.NotificationsZSet.ZRevRange(ctx, int64(9002), 0, -1)
			require.NoError(t, err)
			assert.Equal(t, []string{"888"}, topIntID)

			// Cancelled context
			canceledCtx, cancel := context.WithCancel(ctx)
			cancel()
			assert.ErrorIs(t, repoRedis.ZAddWithCapBatch(canceledCtx, items[:2]), context.Canceled)
		})
	}
}

func TestZAddMultiple_StandaloneAndCluster(t *testing.T) {
	modes := []struct {
		name  string
		setup func(*testing.T) *test.FakeRedisServer
	}{
		{"Standalone", test.SetupTestRedis},
		{"Cluster", test.SetupTestRedisCluster},
	}

	for _, mode := range modes {
		t.Run(mode.name, func(t *testing.T) {
			_ = mode.setup(t)
			ctx := context.Background()

			require.NoError(t, repoRedis.UserSyncLedger.ZAddMultiple(ctx, nil, 1000, "conv_1"))

			// 620 distinct IDs (> defaultBatchChunkSize=500) exercising multi-chunk + pooled CSV buffer
			ids := make([]int64, 620)
			for i := range ids {
				ids[i] = int64(10000 + i)
			}
			const score = 1735200000123.0
			const member = "70001"

			require.NoError(t, repoRedis.UserSyncLedger.ZAddMultiple(ctx, ids, score, member))

			// Verify first, middle, boundary, and last keys
			for _, checkID := range []int64{10000, 10250, 10499, 10500, 10619} {
				gotScore, err := repoRedis.UserSyncLedger.ZScore(ctx, checkID, member)
				require.NoError(t, err)
				assert.InDelta(t, score, gotScore, 1e-6)
			}

			// Also verify collection with DefaultTTL == 0 (NoTTL)
			require.NoError(t, repoRedis.UserInbox.ZAddMultiple(ctx, []int64{1, 2, 3}, 55.5, "m1"))
			for _, checkID := range []int64{1, 2, 3} {
				gotScore, err := repoRedis.UserInbox.ZScore(ctx, checkID, "m1")
				require.NoError(t, err)
				assert.InDelta(t, 55.5, gotScore, 1e-6)
			}

			// Cancelled context
			canceledCtx, cancel := context.WithCancel(ctx)
			cancel()
			assert.ErrorIs(t, repoRedis.UserSyncLedger.ZAddMultiple(canceledCtx, ids[:5], score, member), context.Canceled)
		})
	}
}

func TestZWindowTrackAndCountBatch_StandaloneAndCluster(t *testing.T) {
	modes := []struct {
		name  string
		setup func(*testing.T) *test.FakeRedisServer
	}{
		{"Standalone", test.SetupTestRedis},
		{"Cluster", test.SetupTestRedisCluster},
	}

	for _, mode := range modes {
		t.Run(mode.name, func(t *testing.T) {
			_ = mode.setup(t)
			ctx := context.Background()

			// Empty
			counts, err := repoRedis.AuthorPostWindows.ZWindowTrackAndCountBatch(ctx, nil)
			require.NoError(t, err)
			assert.Nil(t, counts)

			// Single item
			counts, err = repoRedis.AuthorPostWindows.ZWindowTrackAndCountBatch(ctx, []repoRedis.ZWindowTrackAndCountItem{
				{ID: 101, CutoffMs: 1000, CreatedMs: 1500, Member: "p1", TTL: time.Hour},
			})
			require.NoError(t, err)
			assert.Equal(t, []int64{1}, counts)

			// Multi-item batch: same author multiple posts + pruning + out-of-window item
			batch := []repoRedis.ZWindowTrackAndCountItem{
				{ID: 101, CutoffMs: 1000, CreatedMs: 2000, Member: "p2", TTL: time.Hour}, // 2 in window
				{ID: 101, CutoffMs: 1600, CreatedMs: 2500, Member: "p3", TTL: time.Hour}, // p1 pruned -> 2 in window
				{ID: 102, CutoffMs: 1000, CreatedMs: 500, Member: "p_old", TTL: time.Hour},
				{ID: 103, CutoffMs: 1000, CreatedMs: 1200, Member: "p4", TTL: time.Hour},
			}
			counts, err = repoRedis.AuthorPostWindows.ZWindowTrackAndCountBatch(ctx, batch)
			require.NoError(t, err)
			assert.Equal(t, []int64{2, 2, 0, 1}, counts)
		})
	}
}

func TestZSetPackedAndInt64IDsWithRefreshTTL_StandaloneAndCluster(t *testing.T) {
	modes := []struct {
		name  string
		setup func(*testing.T) *test.FakeRedisServer
	}{
		{"Standalone", test.SetupTestRedis},
		{"Cluster", test.SetupTestRedisCluster},
	}

	for _, mode := range modes {
		t.Run(mode.name, func(t *testing.T) {
			_ = mode.setup(t)
			ctx := context.Background()

			// Missing key -> nil, nil, nil
			ids, ttlErr, readErr := repoRedis.NotificationsZSet.ZRevRangeInt64IDsWithRefreshTTL(ctx, 4242, 0, 19)
			require.NoError(t, readErr)
			require.NoError(t, ttlErr)
			assert.Nil(t, ids)

			// Empty entries -> no-op
			require.NoError(t, repoRedis.NotificationsZSet.ZAddInt64WithCapPacked(ctx, 4242, nil, 10))

			// Insert 15 entries capped to maxKeep=10
			entries := make([]repoRedis.ZInt64Entry, 15)
			for i := 0; i < 15; i++ {
				entries[i] = repoRedis.ZInt64Entry{
					Score:  float64(1700000000000 + i*1000),
					Member: int64(80001 + i),
				}
			}
			require.NoError(t, repoRedis.NotificationsZSet.ZAddInt64WithCapPacked(ctx, 4242, entries, 10))

			// Read back top 5 via ZRevRangeInt64IDsWithRefreshTTL
			ids, ttlErr, readErr = repoRedis.NotificationsZSet.ZRevRangeInt64IDsWithRefreshTTL(ctx, 4242, 0, 4)
			require.NoError(t, readErr)
			require.NoError(t, ttlErr)
			assert.Equal(t, []int64{80015, 80014, 80013, 80012, 80011}, ids)

			// Verify exact cap = 10
			allIDs, ttlErr, readErr := repoRedis.NotificationsZSet.ZRevRangeInt64IDsWithRefreshTTL(ctx, 4242, 0, -1)
			require.NoError(t, readErr)
			require.NoError(t, ttlErr)
			assert.Equal(t, []int64{80015, 80014, 80013, 80012, 80011, 80010, 80009, 80008, 80007, 80006}, allIDs)

			// Non-numeric member is silently skipped, matching ParseInt64List semantics
			require.NoError(t, repoRedis.NotificationsZSet.ZAdd(ctx, int64(4242), float64(1799999999999), "not_a_number"))
			idsSkip, ttlErr, readErr := repoRedis.NotificationsZSet.ZRevRangeInt64IDsWithRefreshTTL(ctx, 4242, 0, 2)
			require.NoError(t, readErr)
			require.NoError(t, ttlErr)
			assert.Equal(t, []int64{80015, 80014}, idsSkip)

			// Uncapped (maxKeep <= 0) & > 500 entries
			largeEntries := make([]repoRedis.ZInt64Entry, 550)
			for i := range largeEntries {
				largeEntries[i] = repoRedis.ZInt64Entry{
					Score:  float64(i + 1),
					Member: int64(900001 + i),
				}
			}
			require.NoError(t, repoRedis.NotificationsZSet.ZAddInt64WithCapPacked(ctx, 4243, largeEntries, 0))
			card, err := repoRedis.NotificationsZSet.ZCard(ctx, int64(4243))
			require.NoError(t, err)
			assert.Equal(t, int64(550), card)

			top3, ttlErr, readErr := repoRedis.NotificationsZSet.ZRevRangeInt64IDsWithRefreshTTL(ctx, 4243, 0, 2)
			require.NoError(t, readErr)
			require.NoError(t, ttlErr)
			assert.Equal(t, []int64{900550, 900549, 900548}, top3)
		})
	}
}
