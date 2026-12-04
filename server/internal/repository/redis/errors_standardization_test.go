package redis_test

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	repoRedis "github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRedisErrorContractsAndBestEffortPaths(t *testing.T) {
	t.Run("ErrNotFound and IsNotFound preserve cache-miss semantics via numan_error.Is", func(t *testing.T) {
		_ = test.SetupTestRedis(t)
		ctx := context.Background()

		_, err := repoRedis.Users.GetBytes(ctx, int64(999999))
		require.Error(t, err)
		assert.True(t, repoRedis.IsNotFound(err))
		assert.True(t, numan_error.Is(err, repoRedis.ErrNotFound))

		_, err = repoRedis.GraphEdges.HGet(ctx, "missing_hash", "missing_field")
		require.Error(t, err)
		assert.True(t, repoRedis.IsNotFound(err))

		_, err = repoRedis.RankedPosts.ZScore(ctx, "missing_zset", "missing_member")
		require.Error(t, err)
		assert.True(t, repoRedis.IsNotFound(err))

		assert.False(t, repoRedis.IsNotFound(nil))
		assert.False(t, repoRedis.IsNotFound(repoRedis.ErrNotInitialized))
		assert.False(t, repoRedis.IsNotFound(numan_error.New("other error")))
	})

	t.Run("Uninitialized collection returns ErrNotInitialized or wrapped AppError", func(t *testing.T) {
		ctx := context.Background()
		uninit := &repoRedis.Collection{Prefix: "uninit"}

		_, err := uninit.GetBytes(ctx, "k1")
		require.Error(t, err)
		assert.True(t, numan_error.Is(err, repoRedis.ErrNotInitialized))

		_, err = uninit.ApplyVariablesPatchAtomic(ctx, "overrides", "version", map[string]string{"a": "1"}, nil)
		require.Error(t, err)
		appErr, ok := numan_error.AsAppError(err)
		require.True(t, ok)
		assert.Equal(t, http.StatusInternalServerError, appErr.HTTPStatus)
		assert.Equal(t, numan_error.CodeInternalError, appErr.Code)
		assert.True(t, numan_error.Is(err, repoRedis.ErrNotInitialized))

		_, _, err = uninit.LoadVariablesStateAtomic(ctx, "overrides", "version")
		require.Error(t, err)
		appErr, ok = numan_error.AsAppError(err)
		require.True(t, ok)
		assert.Equal(t, numan_error.CodeInternalError, appErr.Code)
		assert.True(t, numan_error.Is(err, repoRedis.ErrNotInitialized))
	})

	t.Run("Best-effort Expire and SRem failures log warning without failing primary operation", func(t *testing.T) {
		srv := test.SetupTestRedis(t)
		ctx := context.Background()

		// 1. CFReserve best-effort EXPIRE failure
		srv.SetFailCmd("EXPIRE", numan_error.New("injected expire failure"))
		err := repoRedis.CuckooUserRecoSkips.CFReserve(ctx, int64(42), 1000)
		require.NoError(t, err)

		// 2. ZUnionStore best-effort EXPIRE failure (using collection with non-zero DefaultTTL)
		require.NoError(t, repoRedis.FeedsMailbox.ZAdd(ctx, "src_a", 1.0, "m1"))
		require.NoError(t, repoRedis.FeedsMailbox.ZAdd(ctx, "src_b", 2.0, "m2"))
		err = repoRedis.FeedsMailbox.ZUnionStore(ctx, "dst_union", []any{"src_a", "src_b"}, "MAX")
		require.NoError(t, err)
		srv.SetFailCmd("EXPIRE", nil)

		merged, err := repoRedis.FeedsMailbox.ZRevRange(ctx, "dst_union", 0, -1)
		require.NoError(t, err)
		assert.Equal(t, []string{"m2", "m1"}, merged)

		// 3. ListClusterNodePayloads best-effort stale SREM failure
		require.NoError(t, repoRedis.RegisterClusterNode(ctx, "eu-west", "node-alive", map[string]any{"id": 1}, time.Minute))
		require.NoError(t, repoRedis.RegisterClusterNode(ctx, "eu-west", "node-stale", map[string]any{"id": 2}, time.Minute))
		// Delete only the entry key of node-stale while leaving it in cluster:nodes:eu-west index
		require.NoError(t, repoRedis.DeleteKeyOnCore(ctx, "cluster:node:eu-west:node-stale"))

		srv.SetFailCmd("SREM", numan_error.New("injected srem failure"))
		payloads, err := repoRedis.ListClusterNodePayloads(ctx, "eu-west")
		srv.SetFailCmd("SREM", nil)
		require.NoError(t, err)
		require.Len(t, payloads, 1)
		assert.Contains(t, string(payloads[0]), `"id":1`)
	})

	t.Run("Health Ping returns standardized AppError on failure", func(t *testing.T) {
		srv := test.SetupTestRedis(t)
		ctx := context.Background()

		srv.SetFailCmd("PING", numan_error.New("ping timeout"))
		defer srv.SetFailCmd("PING", nil)

		for _, fn := range []func(context.Context) error{
			repoRedis.PingCore,
			repoRedis.PingObjects,
			repoRedis.PingPubSub,
		} {
			err := fn(ctx)
			require.Error(t, err)
			appErr, ok := numan_error.AsAppError(err)
			require.True(t, ok)
			assert.Equal(t, http.StatusServiceUnavailable, appErr.HTTPStatus)
			assert.Equal(t, numan_error.CodeCacheError, appErr.Code)
		}
	})

	t.Run("EnqueueDB returns AppError on marshal or Redis failure", func(t *testing.T) {
		srv := test.SetupTestRedis(t)
		ctx := context.Background()

		// Non-JSON-serializable payload (channel)
		err := repoRedis.EnqueueDB(ctx, 1, 1, repoRedis.EntityPost, repoRedis.ActionCreate, make(chan int), repoRedis.TargetAll)
		require.Error(t, err)
		appErr, ok := numan_error.AsAppError(err)
		require.True(t, ok)
		assert.Equal(t, http.StatusInternalServerError, appErr.HTTPStatus)
		assert.Equal(t, numan_error.CodeInternalError, appErr.Code)

		// Redis pipeline failure
		srv.SetFailCmd("RPUSH", numan_error.New("redis down"))
		err = repoRedis.EnqueueDB(ctx, 2, 2, repoRedis.EntityPost, repoRedis.ActionCreate, map[string]any{"k": "v"}, repoRedis.TargetAll)
		srv.SetFailCmd("RPUSH", nil)
		require.Error(t, err)
		appErr, ok = numan_error.AsAppError(err)
		require.True(t, ok)
		assert.Equal(t, http.StatusInternalServerError, appErr.HTTPStatus)
		assert.Equal(t, numan_error.CodeInternalError, appErr.Code)
	})
}
