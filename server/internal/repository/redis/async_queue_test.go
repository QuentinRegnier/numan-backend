package redis_test

import (
	"context"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/user_recommendation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEnqueueDB_ActionGenerateUserRecommendations(t *testing.T) {
	test.SetupTestRedis(t)
	ctx := context.Background()

	payload := user_recommendation_models.GenerateUserRecommendationsJobPayload{
		UserID:      12345,
		Force:       true,
		TriggeredBy: "test",
		RequestedAt: 1700000000000,
	}

	err := redis.EnqueueDB(
		ctx,
		12345,
		12345,
		redis.EntityUserRecommendation,
		redis.ActionGenerateUserRecommendations,
		payload,
		redis.TargetWorker,
	)
	require.NoError(t, err)

	shardIdx := redis.GetShardID(12345)
	batch, errPop := redis.PopSmartBatchBlocking(ctx, shardIdx, 10)
	require.NoError(t, errPop)
	require.Len(t, batch, 1)
	assert.Equal(t, int64(12345), batch[0].ID)
	assert.Equal(t, redis.EntityUserRecommendation, batch[0].Type)
	assert.Equal(t, redis.ActionGenerateUserRecommendations, batch[0].Action)
	assert.Equal(t, redis.TargetWorker, batch[0].Targets)
}

func TestEnqueueDBBatch_SinglePipelineAggregatesShardStats(t *testing.T) {
	test.SetupTestRedis(t)
	ctx := context.Background()

	items := []redis.EnqueueItem{
		{ID: 5001, PartitionKey: 9001, Entity: redis.EntityUser, Action: redis.ActionCreate, Data: map[string]any{"id": 5001}, Target: redis.TargetAll},
		{ID: 5002, PartitionKey: 9001, Entity: redis.EntitySession, Action: redis.ActionCreate, Data: map[string]any{"id": 5002}, Target: redis.TargetAll},
		{ID: 5003, PartitionKey: 9001, Entity: redis.EntityLCENLog, Action: redis.ActionCreate, Data: map[string]any{"id": 5003}, Target: redis.TargetPostgres},
	}

	require.NoError(t, redis.EnqueueDBBatch(ctx, items))

	shardIdx := redis.GetShardID(9001)
	popped, err := redis.PopSmartBatchBlocking(ctx, shardIdx, 10)
	require.NoError(t, err)
	require.Len(t, popped, 3)
	assert.Equal(t, int64(5001), popped[0].ID)
	assert.Equal(t, int64(5002), popped[1].ID)
	assert.Equal(t, int64(5003), popped[2].ID)
	assert.Equal(t, redis.TargetPostgres, popped[2].Targets)
}

func TestPipelineHelpers_SessionBundleAndSIsMemberBatch(t *testing.T) {
	test.SetupTestRedis(t)
	ctx := context.Background()

	type sampleObj struct {
		ID   int64  `msgpack:"id"`
		Name string `msgpack:"name"`
	}

	// 1. SetObjectAndPrimitive
	require.NoError(t, redis.SetObjectAndPrimitive(
		ctx,
		redis.Sessions, int64(7701), sampleObj{ID: 7701, Name: "dev-1"},
		redis.SessionIndexes, "1001:fb-1", int64(7701),
	))

	gotID, err := redis.SessionIndexes.GetInt64(ctx, "1001:fb-1")
	require.NoError(t, err)
	assert.Equal(t, int64(7701), gotID)

	var gotObj sampleObj
	require.NoError(t, redis.Sessions.GetObject(ctx, int64(7701), &gotObj))
	assert.Equal(t, "dev-1", gotObj.Name)

	// 2. SetPrimitiveAndDeleteKeys
	require.NoError(t, redis.SetPrimitiveAndDeleteKeys(
		ctx,
		redis.SessionBlacklist, "1001:fb-1", "1",
		redis.CollectionKeyTarget{Collection: redis.SessionIndexes, ID: "1001:fb-1"},
		redis.CollectionKeyTarget{Collection: redis.Sessions, ID: int64(7701)},
	))

	blBytes, err := redis.SessionBlacklist.GetBytes(ctx, "1001:fb-1")
	require.NoError(t, err)
	assert.Equal(t, "1", string(blBytes))
	_, err = redis.SessionIndexes.GetInt64(ctx, "1001:fb-1")
	assert.Error(t, err)
	assert.Error(t, redis.Sessions.GetObject(ctx, int64(7701), &gotObj))

	// 3. SIsMemberBatch
	require.NoError(t, redis.BanEvasionIdentityBlacklist.SAdd(ctx, "email", "hash-banned-email"))
	hits, err := redis.BanEvasionIdentityBlacklist.SIsMemberBatch(ctx, []redis.SetMemberCheck{
		{Key: "email", Member: "hash-banned-email"},
		{Key: "phone", Member: "hash-clean-phone"},
		{Key: "device:firebase", Member: "hash-clean-dev"},
	})
	require.NoError(t, err)
	assert.Equal(t, []bool{true, false, false}, hits)
}
