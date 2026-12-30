package cache_service_test

import (
	"context"
	"database/sql/driver"
	"sync/atomic"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/mongo"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRelationValuesFromCallerBatch_BatchedMissResolution(t *testing.T) {
	ctx := context.Background()
	_ = test.SetupTestRedis(t)
	defer test.ResetCollections()
	mongo.Relations = nil

	// Seed L1 hit for target 10 only; 20, 30, 40 miss L1 and resolve in 1 single PG batch query.
	require.NoError(t, redis.SpeedRelations.HSet(ctx, int64(100), "10", variables.RelationStateFriend))

	var pgCalls atomic.Int32
	test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
		pgCalls.Add(1)
		assert.Contains(t, query, "r.secondary_id = $1")
		assert.Contains(t, query, "r.primary_id = ANY($2)")
		return test.NewMockRows(
			[]string{"primary_id", "state"},
			[][]driver.Value{
				{int64(20), int64(variables.RelationStateFollow)},
				{int64(30), int64(variables.RelationStateBlocked)},
			},
		), nil
	}, nil)

	got := cache_service.RelationValuesFromCallerBatch(ctx, 100, []int64{10, 20, 30, 40, 20})
	assert.Equal(t, []int{
		variables.RelationStateFriend,
		variables.RelationStateFollow,
		variables.RelationStateBlocked,
		variables.RelationStateNone,
		variables.RelationStateFollow,
	}, got)
	assert.Equal(t, int32(1), pgCalls.Load(), "all L1 misses must resolve in 1 single PostgreSQL batch query")

	// Verify L1 was healed in batch so a subsequent call performs 0 DB queries
	got2 := cache_service.RelationValuesFromCallerBatch(ctx, 100, []int64{10, 20, 30, 40})
	assert.Equal(t, []int{
		variables.RelationStateFriend,
		variables.RelationStateFollow,
		variables.RelationStateBlocked,
		variables.RelationStateNone,
	}, got2)
	assert.Equal(t, int32(1), pgCalls.Load(), "second call must be served 100% from L1")
}
