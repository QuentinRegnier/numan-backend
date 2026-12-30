package redis_test

import (
	"context"
	"testing"
	"time"

	infraRedis "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMGetPacked_RoundTripAndEdgeCases(t *testing.T) {
	_ = test.SetupTestRedis(t)
	ctx := context.Background()

	t.Run("empty_and_single_id", func(t *testing.T) {
		raws, found, err := redis.NotificationsObj.MGetInt64StringsPacked(ctx, nil)
		require.NoError(t, err)
		assert.Nil(t, raws)
		assert.Nil(t, found)

		require.NoError(t, redis.NotificationsObj.SetManyRawWithTTLPacked(ctx, nil, time.Minute))

		require.NoError(t, redis.NotificationsObj.SetManyRawWithTTLPacked(ctx, []redis.EncodedInt64Item{
			{ID: 1001, Data: []byte("single-val")},
		}, time.Minute))
		raws, found, err = redis.NotificationsObj.MGetInt64StringsPacked(ctx, []int64{1001})
		require.NoError(t, err)
		require.Equal(t, []bool{true}, found)
		require.Equal(t, []string{"single-val"}, raws)
	})

	t.Run("binary_payloads_empty_values_negative_sentinel_misses_and_duplicates", func(t *testing.T) {
		binaryMsgPack := []byte{0x82, 0xa2, 'i', 'd', 0x00, 0x01, ':', '-', '1', ':', ',', '\n', 0xff}
		negSentinel := []byte{0xc0}

		items := []redis.EncodedInt64Item{
			{ID: 10, Data: binaryMsgPack},
			{ID: 20, Data: []byte{}},
			{ID: 30, Data: negSentinel},
			{ID: 40, Data: []byte("-1:fake:length:prefix")},
		}
		require.NoError(t, redis.Media.SetManyRawWithTTLPacked(ctx, items, 60*time.Second))

		ttl, err := infraRedis.Rdb.TTL(ctx, redis.Media.KeyInt64(10)).Result()
		require.NoError(t, err)
		assert.Greater(t, ttl, time.Duration(0))
		assert.LessOrEqual(t, ttl, 60*time.Second)

		ids := []int64{10, 999, 20, 30, 10, 40, 888}
		raws, found, err := redis.Media.MGetInt64StringsPacked(ctx, ids)
		require.NoError(t, err)
		require.Len(t, raws, len(ids))
		require.Equal(t, []bool{true, false, true, true, true, true, false}, found)
		assert.Equal(t, string(binaryMsgPack), raws[0])
		assert.Equal(t, "", raws[1])
		assert.Equal(t, "", raws[2])
		assert.Equal(t, string(negSentinel), raws[3])
		assert.Equal(t, string(binaryMsgPack), raws[4])
		assert.Equal(t, "-1:fake:length:prefix", raws[5])
		assert.Equal(t, "", raws[6])
	})

	t.Run("no_ttl_persists_without_expiration", func(t *testing.T) {
		items := []redis.EncodedInt64Item{
			{ID: 501, Data: []byte("alpha")},
			{ID: 502, Data: []byte("beta")},
		}
		require.NoError(t, redis.UsersLite.SetManyRawWithTTLPacked(ctx, items, 0))
		ttl, err := infraRedis.Rdb.TTL(ctx, redis.UsersLite.KeyInt64(501)).Result()
		require.NoError(t, err)
		assert.LessOrEqual(t, ttl, time.Duration(0))

		raws, found, err := redis.UsersLite.MGetInt64StringsPacked(ctx, []int64{501, 502})
		require.NoError(t, err)
		assert.Equal(t, []bool{true, true}, found)
		assert.Equal(t, []string{"alpha", "beta"}, raws)
	})

	t.Run("chunking_over_500_items", func(t *testing.T) {
		const total = 525
		items := make([]redis.EncodedInt64Item, total)
		ids := make([]int64, total)
		for i := 0; i < total; i++ {
			id := int64(70000 + i)
			ids[i] = id
			items[i] = redis.EncodedInt64Item{ID: id, Data: []byte{byte(i & 0xff), ':', 0x00, byte((i >> 8) & 0xff)}}
		}
		require.NoError(t, redis.NotificationsObj.SetManyRawPacked(ctx, items))

		raws, found, err := redis.NotificationsObj.MGetInt64StringsPacked(ctx, ids)
		require.NoError(t, err)
		require.Len(t, raws, total)
		for i := 0; i < total; i++ {
			assert.True(t, found[i], "index %d missing", i)
			assert.Equal(t, string(items[i].Data), raws[i], "index %d mismatch", i)
		}
	})
}
