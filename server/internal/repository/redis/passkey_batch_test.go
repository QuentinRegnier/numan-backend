package redis_test

import (
	"context"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	repoRedis "github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCollection_SetManyRawStrings(t *testing.T) {
	ctx := context.Background()

	t.Run("standalone_binary_safe_dedup_and_ttl", func(t *testing.T) {
		_ = test.SetupTestRedis(t)

		// Include tricky bytes (: ; \x00 \r \n) to prove length-prefixed framing is binary-safe.
		sharedVal := []byte{0x00, ':', ';', '\r', '\n', 0xff, 'o', 'k'}
		listVal := []byte("list:payload;with\x00nulls")
		emptyVal := []byte{}

		items := []repoRedis.EncodedStringItem{
			{Key: "user:42", Data: listVal},
			{Key: "5001", Data: sharedVal},
			{Key: "cred:c:1;x", Data: sharedVal}, // exact same backing slice -> triggers vlen=-1 dedup
			{Key: "empty", Data: emptyVal},
		}

		require.NoError(t, repoRedis.Passkeys.SetManyRawStringsWithTTL(ctx, items, 30*time.Second))

		gotList, err := repoRedis.Passkeys.GetBytes(ctx, "user:42")
		require.NoError(t, err)
		assert.Equal(t, listVal, gotList)

		gotID, err := repoRedis.Passkeys.GetBytes(ctx, int64(5001))
		require.NoError(t, err)
		assert.Equal(t, sharedVal, gotID)

		gotCred, err := repoRedis.Passkeys.GetBytes(ctx, "cred:c:1;x")
		require.NoError(t, err)
		assert.Equal(t, sharedVal, gotCred)

		gotEmpty, err := repoRedis.Passkeys.GetBytes(ctx, "empty")
		require.NoError(t, err)
		assert.Empty(t, gotEmpty)

		ttl, err := repoRedis.Passkeys.TTL(ctx, "user:42")
		require.NoError(t, err)
		assert.Greater(t, ttl, time.Duration(0))
		assert.LessOrEqual(t, ttl, 30*time.Second)
	})

	t.Run("standalone_empty_and_single_item_and_zero_ttl", func(t *testing.T) {
		_ = test.SetupTestRedis(t)

		require.NoError(t, repoRedis.Passkeys.SetManyRawStrings(ctx, nil))
		require.NoError(t, repoRedis.Passkeys.SetManyRawStringsWithTTL(ctx, []repoRedis.EncodedStringItem{
			{Key: "single", Data: []byte("one")},
		}, 0))

		got, err := repoRedis.Passkeys.GetBytes(ctx, "single")
		require.NoError(t, err)
		assert.Equal(t, []byte("one"), got)

		require.NoError(t, repoRedis.Passkeys.SetManyRawStringsWithTTL(ctx, []repoRedis.EncodedStringItem{
			{Key: "k1", Data: []byte("v1")},
			{Key: "k2", Data: []byte("v2")},
		}, 0))
		v1, err := repoRedis.Passkeys.GetBytes(ctx, "k1")
		require.NoError(t, err)
		assert.Equal(t, []byte("v1"), v1)
		v2, err := repoRedis.Passkeys.GetBytes(ctx, "k2")
		require.NoError(t, err)
		assert.Equal(t, []byte("v2"), v2)
	})

	t.Run("cluster_mode_pipeline_fallback_crossslot_safe", func(t *testing.T) {
		_ = test.SetupTestRedisCluster(t)

		sharedVal := []byte{0xde, 0xad, 0xbe, 0xef}
		items := []repoRedis.EncodedStringItem{
			{Key: "user:77", Data: []byte("user-list")},
			{Key: "7001", Data: sharedVal},
			{Key: "cred:cluster-cred-1", Data: sharedVal},
		}
		require.NoError(t, repoRedis.Passkeys.SetManyRawStrings(ctx, items))

		gotUser, err := repoRedis.Passkeys.GetBytes(ctx, "user:77")
		require.NoError(t, err)
		assert.Equal(t, []byte("user-list"), gotUser)

		gotID, err := repoRedis.Passkeys.GetBytes(ctx, int64(7001))
		require.NoError(t, err)
		assert.Equal(t, sharedVal, gotID)

		gotCred, err := repoRedis.Passkeys.GetBytes(ctx, "cred:cluster-cred-1")
		require.NoError(t, err)
		assert.Equal(t, sharedVal, gotCred)
	})
}
