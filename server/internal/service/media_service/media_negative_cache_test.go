package media_service

import (
	"context"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/media_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/stretchr/testify/require"
)

func TestMediaNegativeCache_SetHitAndOverwrite(t *testing.T) {
	test.SetupTestRedis(t)
	ctx := context.Background()

	// 1. Miss initial (pas encore en cache négatif)
	_, negHit, err := object_cache_service.GetMediaFromObjectCacheWithNeg(ctx, 900001)
	require.Error(t, err)
	require.False(t, negHit)

	// 2. Écriture cache négatif unitaire -> negHit == true et 404 NotFound
	require.NoError(t, object_cache_service.SetMediaNegativeCache(ctx, 900001))
	_, negHit, err = object_cache_service.GetMediaFromObjectCacheWithNeg(ctx, 900001)
	require.True(t, negHit)
	appErr, ok := numan_error.AsAppError(err)
	require.True(t, ok)
	require.Equal(t, numan_error.CodeNotFound, appErr.Code)

	// GetMediaFromObjectCache retourne aussi 404 NotFound
	_, errCompat := object_cache_service.GetMediaFromObjectCache(ctx, 900001)
	require.Error(t, errCompat)

	// getMediaCascade retourne immédiatement 404 sans toucher Mongo ni Postgres
	_, errCascade := getMediaCascade(ctx, 900001)
	require.Error(t, errCascade)
	appErrCascade, ok := numan_error.AsAppError(errCascade)
	require.True(t, ok)
	require.Equal(t, numan_error.CodeNotFound, appErrCascade.Code)

	// 3. Invalidation automatique par écriture normale du média
	realMedia := media_models.MediaPayload{
		ID:          900001,
		OwnerID:     42,
		StoragePath: "users/42/avatar.avif",
		Visibility:  variables.MediaVisibilityPublic,
	}
	require.NoError(t, object_cache_service.SetMediaInObjectCache(ctx, realMedia))
	got, negHit, err := object_cache_service.GetMediaFromObjectCacheWithNeg(ctx, 900001)
	require.NoError(t, err)
	require.False(t, negHit)
	require.Equal(t, realMedia, got)

	// 4. Batch cache négatif + vérification MGetInt64Strings et PreloadMediaPayloadsL1
	require.NoError(t, object_cache_service.SetMediaNegativeCacheBatch(ctx, []int64{900002, 900003}))
	raws, found, errMGet := redis.Media.MGetInt64Strings(ctx, []int64{900001, 900002, 900003, 900004})
	require.NoError(t, errMGet)
	require.Equal(t, []bool{true, true, true, false}, found)
	require.False(t, object_cache_service.IsMediaNegativeCacheRaw(raws[0]))
	require.True(t, object_cache_service.IsMediaNegativeCacheRaw(raws[1]))
	require.True(t, object_cache_service.IsMediaNegativeCacheRaw(raws[2]))

	preloaded := PreloadMediaPayloadsL1(ctx, []int64{900001, 900002, 900003})
	require.Equal(t, realMedia, preloaded[900001])
	require.Equal(t, int64(0), preloaded[900002].ID)
	require.Equal(t, int64(0), preloaded[900003].ID)
}
