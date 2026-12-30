package media_service

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/media_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func setupTestWatermarkEnv(t *testing.T) {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	t.Setenv("WATERMARK_API_URL", "https://api.numan.app")
	t.Setenv("WATERMARK_CAPABILITY_ALG", "ed25519")
	t.Setenv("WATERMARK_CAPABILITY_SIGNING_PRIVATE_KEY", base64.StdEncoding.EncodeToString(priv))
	t.Setenv("WATERMARK_CAPABILITY_ACTIVE_KEY_ID", "wm-batch-test")
}

func TestRequestMediaCache_CoalescingAndPreloadPopulation(t *testing.T) {
	_ = test.SetupTestRedis(t)
	setupTestWatermarkEnv(t)

	ctx := WithRequestMediaCache(context.Background())

	// Seed 10 public media payloads in L1 Redis
	mediaIDs := make([]int64, 10)
	for i := 0; i < 10; i++ {
		mid := int64(810000 + i)
		mediaIDs[i] = mid
		require.NoError(t, object_cache_service.SetMediaInObjectCache(ctx, media_models.MediaPayload{
			ID:          mid,
			OwnerID:     int64(2000 + i),
			StoragePath: fmt.Sprintf("posts/%d.avif", mid),
			Visibility:  variables.MediaVisibilityPublic,
			CreatedAt:   1735000000000,
			UpdatedAt:   1735000000000,
		}))
	}

	// 1. Concurrent getMediaCascade calls coalesce safely under -race
	const goroutines = 12
	var wg sync.WaitGroup
	errs := make([]error, goroutines)
	ids := make([]int64, goroutines)
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			mp, err := getMediaCascade(ctx, mediaIDs[0])
			errs[idx] = err
			ids[idx] = mp.ID
		}(g)
	}
	wg.Wait()
	for g := 0; g < goroutines; g++ {
		require.NoError(t, errs[g])
		assert.Equal(t, mediaIDs[0], ids[g])
	}

	// 2. PreloadMediaPayloadsL1 populates reqCache so subsequent batch lookup works without Redis
	preloaded := PreloadMediaPayloadsL1(ctx, mediaIDs)
	require.Len(t, preloaded, 10)
	reqCache := getRequestMediaCache(ctx)
	require.NotNil(t, reqCache)
	for _, mid := range mediaIDs {
		mp, err, ok := loadRequestMediaEntry(reqCache, mid)
		require.True(t, ok, "expected media %d in reqCache", mid)
		require.NoError(t, err)
		assert.Equal(t, mid, mp.ID)
	}

	// 3. Parallel signing in FormatMediaViewsFromPreloaded (len >= 8) preserves exact order
	views := FormatMediaViewsFromPreloaded(ctx, mediaIDs, 2000, 50001, 1001, preloaded)
	require.Len(t, views, 10)
	for i, v := range views {
		assert.Equal(t, mediaIDs[i], v.MediaID)
		assert.True(t, strings.HasPrefix(v.URL, "https://api.numan.app/process?cap="))
	}

	// 4. Deferred allocation when 0 public media in preloaded map returns empty non-nil slice
	nonPublicMap := map[int64]media_models.MediaPayload{
		990001: {ID: 990001, Visibility: variables.MediaVisibilitySoftDeleted},
		990002: {},
	}
	emptyViews := FormatMediaViewsFromPreloaded(ctx, []int64{990001, 990002}, 2000, 50001, 1001, nonPublicMap)
	assert.NotNil(t, emptyViews)
	assert.Empty(t, emptyViews)
}

func TestGenerateAvatarViewsBatch_ParallelSigningAndMixedVisibilities(t *testing.T) {
	_ = test.SetupTestRedis(t)
	setupTestWatermarkEnv(t)

	ctx := WithRequestMediaCache(context.Background())

	reqs := make([]AvatarMediaRequest, 0, 12)
	// 10 public avatars -> triggers parallel signing (len >= 8)
	for i := 0; i < 10; i++ {
		mid := int64(820000 + i)
		require.NoError(t, object_cache_service.SetMediaInObjectCache(ctx, media_models.MediaPayload{
			ID:          mid,
			OwnerID:     int64(3000 + i),
			StoragePath: fmt.Sprintf("avatars/%d.avif", mid),
			Visibility:  variables.MediaVisibilityPublic,
			CreatedAt:   1735000000000,
			UpdatedAt:   1735000000000,
		}))
		reqs = append(reqs, AvatarMediaRequest{MediaID: mid, AuthorID: int64(3000 + i)})
	}
	// 1 quarantine avatar -> 403 CodeMediaUnderReview
	require.NoError(t, object_cache_service.SetMediaInObjectCache(ctx, media_models.MediaPayload{
		ID:          820090,
		OwnerID:     3090,
		StoragePath: "avatars/820090.avif",
		Visibility:  variables.MediaVisibilityQuarantine,
	}))
	reqs = append(reqs, AvatarMediaRequest{MediaID: 820090, AuthorID: 3090})

	// 1 rejected avatar -> 403 CodeMediaRejected
	require.NoError(t, object_cache_service.SetMediaInObjectCache(ctx, media_models.MediaPayload{
		ID:          820091,
		OwnerID:     3091,
		StoragePath: "avatars/820091.avif",
		Visibility:  variables.MediaVisibilityRejected,
	}))
	reqs = append(reqs, AvatarMediaRequest{MediaID: 820091, AuthorID: 3091})

	views, errs := GenerateAvatarViewsBatch(ctx, reqs, 1001)
	require.Len(t, views, 12)
	require.Len(t, errs, 12)

	for i := 0; i < 10; i++ {
		require.NoError(t, errs[i])
		assert.Equal(t, int64(820000+i), views[i].MediaID)
		assert.True(t, strings.HasPrefix(views[i].URL, "https://api.numan.app/process?cap="))
	}

	appErrQ, okQ := numan_error.AsAppError(errs[10])
	require.True(t, okQ)
	assert.Equal(t, numan_error.CodeMediaUnderReview, appErrQ.Code)

	appErrR, okR := numan_error.AsAppError(errs[11])
	require.True(t, okR)
	assert.Equal(t, numan_error.CodeMediaRejected, appErrR.Code)
}
