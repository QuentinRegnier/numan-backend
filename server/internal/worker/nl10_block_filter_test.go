package worker

import (
	"context"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPurifyBatch_BlocksMutationsForBlockedUserPreservesDeletesAndReports(t *testing.T) {
	_ = test.SetupTestRedis(t)
	ctx := context.Background()

	const blockedUID int64 = 666001
	const activeUID int64 = 666002

	require.NoError(t, cache_service.SetUserBlockState(ctx, blockedUID, cache_service.UserBlockStateBlocked))

	events := []redis.AsyncEvent{
		// Must be DROPPED: blocked user creating a post
		{ID: 1, Type: redis.EntityPost, Action: redis.ActionCreate, Payload: map[string]any{"user_id": float64(blockedUID)}},
		// Must be DROPPED: blocked user updating session
		{ID: 2, Type: redis.EntitySession, Action: redis.ActionUpdate, Payload: map[string]any{"user_id": float64(blockedUID)}},
		// Must be KEPT: deletion / cleanup for blocked user
		{ID: 3, Type: redis.EntitySession, Action: redis.ActionDelete, Payload: map[string]any{"user_id": float64(blockedUID)}},
		// Must be KEPT: moderation report / legal compliance event
		{ID: 4, Type: redis.EntityReport, Action: redis.ActionCreate, Payload: map[string]any{"reporter_id": float64(blockedUID)}},
		// Must be KEPT: active user creating a post
		{ID: 5, Type: redis.EntityPost, Action: redis.ActionCreate, Payload: map[string]any{"user_id": float64(activeUID)}},
	}

	purified := purifyBatch(ctx, events)

	keptIDs := make([]int64, 0, len(purified))
	for _, ev := range purified {
		keptIDs = append(keptIDs, ev.ID)
	}

	assert.NotContains(t, keptIDs, int64(1), "blocked user post insert must be dropped")
	assert.NotContains(t, keptIDs, int64(2), "blocked user session update must be dropped")
	assert.Contains(t, keptIDs, int64(3), "delete/cleanup events must be preserved")
	assert.Contains(t, keptIDs, int64(4), "moderation report events must be preserved")
	assert.Contains(t, keptIDs, int64(5), "active user post insert must be preserved")
}
