package sync_service_test

import (
	"context"
	"database/sql/driver"
	"strings"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/like_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/post_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/sync_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/like_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/saved_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/sync_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNL7_AtomicFIFOJournal_IdempotencyAndConflict(t *testing.T) {
	_ = test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(21))
	ctx := context.Background()

	const uid int64 = 901001
	const postID int64 = 700001

	require.NoError(t, object_cache_service.SetPostInObjectCache(ctx, post_models.PostPayload{
		ID:         postID,
		UserID:     999,
		Visibility: variables.PostVisibilityAll,
	}))

	// 1. Like mutation with client_mutation_id
	r1, err := like_service.TogglePostLikeWithResult(ctx, uid, like_models.LikePostInput{
		PostID:           postID,
		Action:           "like",
		ClientMutationID: "mut-like-1",
	})
	require.NoError(t, err)
	assert.True(t, r1.Success)
	assert.Equal(t, int64(1), r1.InteractionsRev)
	assert.Equal(t, variables.InteractionOpNameLikeAdd, r1.Operation)
	assert.Equal(t, postID, r1.PostID)
	assert.False(t, r1.Replayed)

	// 2. Scenario L: Replay with same client_mutation_id, op, post_id -> returns exact same rev, NO duplicate
	r2, err := like_service.TogglePostLikeWithResult(ctx, uid, like_models.LikePostInput{
		PostID:           postID,
		Action:           "like",
		ClientMutationID: "mut-like-1",
	})
	require.NoError(t, err)
	assert.True(t, r2.Replayed)
	assert.Equal(t, r1.InteractionsRev, r2.InteractionsRev)

	// 3. Scenario M: Reuse same client_mutation_id with DIFFERENT op or post_id -> 409 Conflict
	_, errConflict := like_service.TogglePostLikeWithResult(ctx, uid, like_models.LikePostInput{
		PostID:           postID,
		Action:           "unlike",
		ClientMutationID: "mut-like-1",
	})
	require.Error(t, errConflict)

	// 4. Save mutation shares global monotonic interactions_rev (rev 2)
	rSave, err := saved_service.ToggleSavedWithResult(ctx, uid, postID, variables.SavedActionSave, "mut-save-1")
	require.NoError(t, err)
	assert.Equal(t, int64(2), rSave.InteractionsRev)
	assert.Equal(t, variables.InteractionOpNameSaveAdd, rSave.Operation)

	// 5. Incremental delta sync from Redis Core returns contiguous [1, 2]
	delta, err := sync_service.SyncInteractionsDelta(ctx, uid, sync_models.InteractionDeltaInput{
		AfterRev: 0,
	})
	require.NoError(t, err)
	assert.False(t, delta.SnapshotRequired)
	assert.Equal(t, int64(2), delta.ToRev)
	assert.Equal(t, []string{"redis"}, delta.SourcesUsed)
	require.Len(t, delta.Events, 2)
	assert.Equal(t, variables.InteractionOpNameLikeAdd, delta.Events[0].Op)
	assert.Equal(t, variables.InteractionOpNameSaveAdd, delta.Events[1].Op)
}

func TestNL7_FIFOTrim_FallbackToPostgres_AndGapDetection(t *testing.T) {
	_ = test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(22))
	ctx := context.Background()

	const uid int64 = 902001

	// Temporarily shrink FIFO cap to 3 events to test eviction & multi-tier fallback deterministically
	prevMax := variables.MaxInteractionJournalEvents
	variables.MaxInteractionJournalEvents = 3
	t.Cleanup(func() { variables.MaxInteractionJournalEvents = prevMax })

	for i := 1; i <= 5; i++ {
		_, err := cache_service.RecordInteractionEventAndBroadcast(ctx, uid, variables.InteractionOpLikeAdd, int64(8000+i), "")
		require.NoError(t, err)
	}

	// Redis FIFO now holds only revs [3, 4, 5]; revs [1, 2] were evicted!
	l1Only, err := redis.LoadInteractionEventsRangeL1(ctx, uid, 0, 5, 10)
	require.NoError(t, err)
	require.Len(t, l1Only, 3)
	assert.Equal(t, int64(3), l1Only[0].Rev)

	// Scenario E + F (stitching Redis [3,4,5] + PostgreSQL [1,2] -> complete [1..5])
	test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
		if strings.Contains(query, "func_load_interaction_events_range") {
			return test.NewMockRows(
				[]string{"rev", "op", "post_id", "occurred_at_ms", "client_mutation_id"},
				[][]driver.Value{
					{int64(1), int64(variables.InteractionOpLikeAdd), int64(8001), domain.NowMillis(), ""},
					{int64(2), int64(variables.InteractionOpLikeAdd), int64(8002), domain.NowMillis(), ""},
				},
			), nil
		}
		return test.NewMockRows([]string{"ok"}, nil), nil
	}, nil)

	stitched, err := sync_service.SyncInteractionsDelta(ctx, uid, sync_models.InteractionDeltaInput{
		AfterRev:  0,
		TargetRev: 5,
	})
	require.NoError(t, err)
	assert.False(t, stitched.SnapshotRequired)
	assert.Equal(t, int64(5), stitched.ToRev)
	assert.Equal(t, []string{"redis", "postgres"}, stitched.SourcesUsed)
	require.Len(t, stitched.Events, 5)

	// Scenario F (unresolvable gap: rev 2 missing from ALL tiers -> MUST set SnapshotRequired = true!)
	test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
		if strings.Contains(query, "func_load_interaction_events_range") {
			return test.NewMockRows(
				[]string{"rev", "op", "post_id", "occurred_at_ms", "client_mutation_id"},
				[][]driver.Value{
					{int64(1), int64(variables.InteractionOpLikeAdd), int64(8001), domain.NowMillis(), ""},
				},
			), nil
		}
		return test.NewMockRows([]string{"ok"}, nil), nil
	}, nil)

	gapped, err := sync_service.SyncInteractionsDelta(ctx, uid, sync_models.InteractionDeltaInput{
		AfterRev:  0,
		TargetRev: 5,
	})
	require.NoError(t, err)
	assert.True(t, gapped.SnapshotRequired, "any missing revision after checking all tiers MUST require a snapshot")
	assert.Equal(t, int64(0), gapped.ToRev, "cursor MUST NOT advance past a gap")
}

func TestNL7_SnapshotDirectAndAsyncPagination(t *testing.T) {
	_ = test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(23))
	ctx := context.Background()

	const uid int64 = 903001
	const otherUID int64 = 903002

	// Seed rev = 7
	_, err := redis.AppendInteractionEventAtomic(ctx, uid, variables.InteractionOpLikeAdd, 123, domain.NowMillis(), "", 6)
	require.NoError(t, err)

	test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
		switch {
		case strings.Contains(query, "FROM content.likes"):
			return test.NewMockRows([]string{"target_id"}, [][]driver.Value{{int64(101)}, {int64(102)}, {int64(103)}}), nil
		case strings.Contains(query, "FROM content.saved"):
			return test.NewMockRows([]string{"post_id", "created_at"}, [][]driver.Value{{int64(201), int64(1750000000000)}}), nil
		default:
			return test.NewMockRows([]string{"ok"}, nil), nil
		}
	}, nil)

	meta, err := sync_service.RequestInteractionSnapshot(ctx, uid, sync_models.InteractionSnapshotRequestInput{})
	require.NoError(t, err)
	assert.Equal(t, variables.SnapshotModeDirect, meta.Mode)
	assert.Equal(t, variables.SnapshotStatusReady, meta.Status)
	assert.Equal(t, int64(7), meta.BaseRev)
	assert.Equal(t, 3, meta.TotalLikes)
	assert.Equal(t, 1, meta.TotalSaved)

	// Security: another user MUST be forbidden from reading/downloading this snapshot
	_, errStatus := sync_service.GetInteractionSnapshotStatus(ctx, otherUID, meta.SnapshotID)
	require.Error(t, errStatus)
	_, errDL := sync_service.DownloadInteractionSnapshotPage(ctx, otherUID, sync_models.InteractionSnapshotDownloadInput{
		SnapshotID: meta.SnapshotID,
		Kind:       "likes",
	})
	require.Error(t, errDL)

	// Paginated download returns exact 64-bit string IDs
	p1, err := sync_service.DownloadInteractionSnapshotPage(ctx, uid, sync_models.InteractionSnapshotDownloadInput{
		SnapshotID: meta.SnapshotID,
		Kind:       "likes",
		Offset:     0,
		Limit:      2,
	})
	require.NoError(t, err)
	assert.Equal(t, []string{"101", "102"}, p1.LikedIDs)
	assert.True(t, p1.HasMore)

	p2, err := sync_service.DownloadInteractionSnapshotPage(ctx, uid, sync_models.InteractionSnapshotDownloadInput{
		SnapshotID: meta.SnapshotID,
		Kind:       "likes",
		Offset:     2,
		Limit:      2,
	})
	require.NoError(t, err)
	assert.Equal(t, []string{"103"}, p2.LikedIDs)
	assert.False(t, p2.HasMore)

	pSaved, err := sync_service.DownloadInteractionSnapshotPage(ctx, uid, sync_models.InteractionSnapshotDownloadInput{
		SnapshotID: meta.SnapshotID,
		Kind:       "saved",
	})
	require.NoError(t, err)
	require.Len(t, pSaved.SavedItems, 1)
	assert.Equal(t, int64(201), pSaved.SavedItems[0].PostID)
}
