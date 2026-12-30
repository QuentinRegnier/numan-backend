package redis_test

import (
	"context"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSIsMemberSameMemberBatchInt64(t *testing.T) {
	_ = test.SetupTestRedis(t)
	ctx := context.Background()

	// 1. Empty slice returns nil, nil
	flags, err := redis.PostRepostsSet.SIsMemberSameMemberBatchInt64(ctx, nil, 1001)
	require.NoError(t, err)
	assert.Nil(t, flags)

	// Seed sets: user 1001 reposted posts 50001 and 50003, not 50002 or 50004.
	require.NoError(t, redis.PostRepostsSet.SAdd(ctx, int64(50001), int64(1001)))
	require.NoError(t, redis.PostRepostsSet.SAdd(ctx, int64(50002), int64(2002)))
	require.NoError(t, redis.PostRepostsSet.SAdd(ctx, int64(50003), int64(1001)))

	// 2. Single ID fast-path (hit & miss)
	singleHit, err := redis.PostRepostsSet.SIsMemberSameMemberBatchInt64(ctx, []int64{50001}, 1001)
	require.NoError(t, err)
	assert.Equal(t, []bool{true}, singleHit)

	singleMiss, err := redis.PostRepostsSet.SIsMemberSameMemberBatchInt64(ctx, []int64{50002}, 1001)
	require.NoError(t, err)
	assert.Equal(t, []bool{false}, singleMiss)

	// 3. Batch (Lua EVALSHA on miniredis, or pipeline fallback on FakeRedisServer)
	batchFlags, err := redis.PostRepostsSet.SIsMemberSameMemberBatchInt64(ctx, []int64{50001, 50002, 50003, 50004}, 1001)
	require.NoError(t, err)
	assert.Equal(t, []bool{true, false, true, false}, batchFlags)

	// 4. All misses (sparse empty return)
	allMiss, err := redis.PostRepostsSet.SIsMemberSameMemberBatchInt64(ctx, []int64{50001, 50002, 50003}, 9999)
	require.NoError(t, err)
	assert.Equal(t, []bool{false, false, false}, allMiss)
}
