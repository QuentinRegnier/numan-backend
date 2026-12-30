package object_cache_service_test

import (
	"context"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/map_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestObjectCachePOIReviewService_Lifecycle(t *testing.T) {
	_ = test.SetupTestRedis(t)
	ctx := context.Background()

	review1 := map_models.POIReviewPayload{
		ID:        8001,
		POIID:     5001,
		UserID:    1001,
		Rating:    5,
		Content:   "Magnifique vue !",
		CreatedAt: 1700000001000,
		UpdatedAt: 1700000001000,
	}
	review2 := map_models.POIReviewPayload{
		ID:        8002,
		POIID:     5001,
		UserID:    1002,
		Rating:    4,
		Content:   "Très sympa",
		CreatedAt: 1700000002000,
		UpdatedAt: 1700000002000,
	}

	// 1. Object Cache single & batch
	require.NoError(t, object_cache_service.SetPOIReviewInObjectCache(ctx, review1))
	got1, err := object_cache_service.GetPOIReviewFromObjectCache(ctx, review1.ID)
	require.NoError(t, err)
	assert.Equal(t, review1, got1)

	require.NoError(t, object_cache_service.SetPOIReviewsBatchInObjectCache(ctx, []map_models.POIReviewPayload{review1, review2}))
	found, missing, err := object_cache_service.GetPOIReviewsBatchFromObjectCache(ctx, []int64{8001, 8002, 8003})
	require.NoError(t, err)
	assert.Len(t, found, 2)
	assert.Equal(t, []int64{8003}, missing)

	// 2. User -> Review index
	require.NoError(t, object_cache_service.SetUserPOIReviewID(ctx, 5001, 1001, 8001))
	idxID, err := object_cache_service.GetUserPOIReviewID(ctx, 5001, 1001)
	require.NoError(t, err)
	assert.Equal(t, int64(8001), idxID)

	// 3. ZSET for text reviews (ordered by CreatedAt DESC)
	require.NoError(t, object_cache_service.AddTextReviewToZSET(ctx, 5001, 8001, review1.CreatedAt))
	require.NoError(t, object_cache_service.AddTextReviewToZSET(ctx, 5001, 8002, review2.CreatedAt))

	zsetIDs, err := object_cache_service.GetPOIReviewIDsFromZSET(ctx, 5001, 0, 10)
	require.NoError(t, err)
	assert.Equal(t, []int64{8002, 8001}, zsetIDs)

	// 4. Delete from ZSET, index, and Object Cache
	require.NoError(t, object_cache_service.RemoveTextReviewFromZSET(ctx, 5001, 8001))
	zsetAfter, err := object_cache_service.GetPOIReviewIDsFromZSET(ctx, 5001, 0, 10)
	require.NoError(t, err)
	assert.Equal(t, []int64{8002}, zsetAfter)

	require.NoError(t, object_cache_service.DeleteUserPOIReviewID(ctx, 5001, 1001))
	_, err = object_cache_service.GetUserPOIReviewID(ctx, 5001, 1001)
	require.Error(t, err)

	require.NoError(t, object_cache_service.DeletePOIReviewFromObjectCache(ctx, 8001))
	_, err = object_cache_service.GetPOIReviewFromObjectCache(ctx, 8001)
	require.Error(t, err)

	// 5. PurgePOIReviewsFromL1 removes all remaining indexed reviews, user indexes, and ZSET for a soft-deleted POI
	require.NoError(t, object_cache_service.SetUserPOIReviewID(ctx, 5001, 1002, 8002))
	object_cache_service.PurgePOIReviewsFromL1(ctx, 5001)

	zsetAfterPurge, err := object_cache_service.GetPOIReviewIDsFromZSET(ctx, 5001, 0, 10)
	require.NoError(t, err)
	assert.Empty(t, zsetAfterPurge)

	_, err = object_cache_service.GetPOIReviewFromObjectCache(ctx, 8002)
	require.Error(t, err)

	_, err = object_cache_service.GetUserPOIReviewID(ctx, 5001, 1002)
	require.Error(t, err)
}

func TestObjectCachePOIReviewService_PrefetchAndRehydrateL1(t *testing.T) {
	_ = test.SetupTestRedis(t)
	ctx := context.Background()

	poi := map_models.POIPayload{
		ID:        5002,
		Type:      1,
		Title:     "Notre-Dame",
		Latitude:  48.852968,
		Longitude: 2.349902,
		Address:   "Parvis Notre-Dame, Paris",
	}
	review1 := map_models.POIReviewPayload{
		ID:        8101,
		POIID:     5002,
		UserID:    1001,
		Rating:    5,
		Content:   "Superbe cathédrale",
		CreatedAt: 1700000010000,
		UpdatedAt: 1700000010000,
	}
	review2 := map_models.POIReviewPayload{
		ID:        8102,
		POIID:     5002,
		UserID:    1002,
		Rating:    4,
		Content:   "Magnifique parvis",
		CreatedAt: 1700000020000,
		UpdatedAt: 1700000020000,
	}

	// 1. Single-pass L1 rehydration writes POI + GEO + review objects + ZSET atomically
	require.NoError(t, object_cache_service.RehydratePOIAndReviewsL1(
		ctx,
		poi.ID,
		&poi,
		[]map_models.POIReviewPayload{review1, review2},
		[]map_models.POIReviewPayload{review1, review2},
	))

	// Verify GEO index populated
	geoIDs, err := object_cache_service.SearchPOIIDsInBBox(ctx, 48.84, 2.33, 48.87, 2.37)
	require.NoError(t, err)
	assert.Contains(t, geoIDs, poi.ID)

	// 2. Single-RTT prefetch returns POI + ordered review IDs + decoded payloads with zero missing
	gotPOI, poiFound, zsetIDs, gotReviews, present, missingIDs, err := object_cache_service.PrefetchPOIAndReviewsL1(ctx, poi.ID, 0, 10)
	require.NoError(t, err)
	assert.True(t, poiFound)
	assert.Equal(t, poi.Title, gotPOI.Title)
	assert.Equal(t, []int64{8102, 8101}, zsetIDs)
	require.Len(t, gotReviews, 2)
	assert.Equal(t, []bool{true, true}, present)
	assert.Empty(t, missingIDs)
	assert.Equal(t, review2, gotReviews[0])
	assert.Equal(t, review1, gotReviews[1])

	// 3. Partial object miss reports exact missingIDs while preserving hits
	require.NoError(t, object_cache_service.DeletePOIReviewFromObjectCache(ctx, 8101))
	_, poiFound2, zsetIDs2, gotReviews2, present2, missingIDs2, err := object_cache_service.PrefetchPOIAndReviewsL1(ctx, poi.ID, 0, 10)
	require.NoError(t, err)
	assert.True(t, poiFound2)
	assert.Equal(t, []int64{8102, 8101}, zsetIDs2)
	assert.Equal(t, []bool{true, false}, present2)
	assert.Equal(t, []int64{8101}, missingIDs2)
	assert.Equal(t, review2, gotReviews2[0])
}
