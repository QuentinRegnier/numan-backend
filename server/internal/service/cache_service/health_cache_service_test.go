package cache_service_test

import (
	"context"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHealthCacheService(t *testing.T) {
	t.Run("collapsed single tier pings all three logical tiers", func(t *testing.T) {
		_ = test.SetupTestRedis(t)
		ctx := context.Background()

		require.NoError(t, cache_service.PingRedisCore(ctx))
		require.NoError(t, cache_service.PingRedisObjects(ctx))
		require.NoError(t, cache_service.PingRedisPubSub(ctx))
		assert.False(t, cache_service.HasDedicatedObjectPool())
		assert.False(t, cache_service.HasDedicatedPubSub())
	})

	t.Run("multi-tier reports dedicated object pool and pubsub", func(t *testing.T) {
		_, _, _ = test.SetupTestRedisMultiTier(t)
		ctx := context.Background()

		require.NoError(t, cache_service.PingRedisCore(ctx))
		require.NoError(t, cache_service.PingRedisObjects(ctx))
		require.NoError(t, cache_service.PingRedisPubSub(ctx))
		assert.True(t, cache_service.HasDedicatedObjectPool())
		assert.True(t, cache_service.HasDedicatedPubSub())
	})

	t.Run("ping failures propagate repository AppError without double wrapping", func(t *testing.T) {
		srvCore, srvObj, srvPubSub := test.SetupTestRedisMultiTier(t)
		ctx := context.Background()

		srvCore.SetFailCmd("PING", numan_error.New("core ping down"))
		errCore := cache_service.PingRedisCore(ctx)
		srvCore.SetFailCmd("PING", nil)
		appCore, ok := numan_error.AsAppError(errCore)
		require.True(t, ok)
		assert.Equal(t, numan_error.CodeCacheError, appCore.Code)
		nestedCore, isDoubleCore := numan_error.AsAppError(appCore.Err)
		assert.False(t, isDoubleCore)
		assert.Nil(t, nestedCore)

		srvObj.SetFailCmd("PING", numan_error.New("obj ping down"))
		errObj := cache_service.PingRedisObjects(ctx)
		srvObj.SetFailCmd("PING", nil)
		appObj, ok := numan_error.AsAppError(errObj)
		require.True(t, ok)
		assert.Equal(t, numan_error.CodeCacheError, appObj.Code)
		nestedObj, isDoubleObj := numan_error.AsAppError(appObj.Err)
		assert.False(t, isDoubleObj)
		assert.Nil(t, nestedObj)

		srvPubSub.SetFailCmd("PING", numan_error.New("pubsub ping down"))
		errPub := cache_service.PingRedisPubSub(ctx)
		srvPubSub.SetFailCmd("PING", nil)
		appPub, ok := numan_error.AsAppError(errPub)
		require.True(t, ok)
		assert.Equal(t, numan_error.CodeCacheError, appPub.Code)
		nestedPub, isDoublePub := numan_error.AsAppError(appPub.Err)
		assert.False(t, isDoublePub)
		assert.Nil(t, nestedPub)
	})
}
