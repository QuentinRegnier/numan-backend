package map_service_test

import (
	"context"
	"database/sql/driver"
	"encoding/json"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/map_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/map_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPOIReviewService_UnifiedRatingTextFilterUpdateDelete(t *testing.T) {
	srv := test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(1))
	ctx := context.Background()

	// Seed POI in L1
	require.NoError(t, object_cache_service.SetPOIInObjectCache(ctx, map_models.POIPayload{
		ID:        5001,
		Type:      1,
		Title:     "Louvre",
		Latitude:  48.860611,
		Longitude: 2.337644,
		Address:   "Rue de Rivoli, Paris",
	}))

	// Seed user profiles in SpeedCache L1
	require.NoError(t, redis.UsersLite.SetObject(ctx, int64(1001), lite_models.UserLiteRequest{ID: 1001, Username: "alice"}))
	require.NoError(t, redis.UsersLite.SetObject(ctx, int64(1002), lite_models.UserLiteRequest{ID: 1002, Username: "bob"}))

	// 1. User 1001 posts a rating ONLY (empty content)
	out1, err := map_service.CreatePOIReviewService(ctx, 1001, map_models.CreatePOIReviewInput{
		POIID:   5001,
		Rating:  5,
		Content: "",
	})
	require.NoError(t, err)
	assert.False(t, out1.IsUpdate)
	assert.InDelta(t, 5.0, out1.POIRating, 0.0001)
	assert.Equal(t, 1, out1.POICommentCount)
	assert.Equal(t, "", out1.Review.Content)
	assert.Equal(t, "alice", out1.Review.AuthorUsername)

	// Verify pure rating is NOT returned by GetPOIReviewsService
	getOut1, err := map_service.GetPOIReviewsService(ctx, 1001, map_models.GetPOIReviewsInput{POIID: 5001, Limit: 20, Offset: 0})
	require.NoError(t, err)
	assert.Empty(t, getOut1.Reviews)

	// 2. User 1002 posts a text review (rating=3)
	out2, err := map_service.CreatePOIReviewService(ctx, 1002, map_models.CreatePOIReviewInput{
		POIID:   5001,
		Rating:  3,
		Content: "Beaucoup de monde",
	})
	require.NoError(t, err)
	assert.False(t, out2.IsUpdate)
	assert.InDelta(t, 4.0, out2.POIRating, 0.0001) // (5 + 3) / 2 = 4.0
	assert.Equal(t, 2, out2.POICommentCount)

	// GetPOIReviewsService returns ONLY User 1002's text review
	getOut2, err := map_service.GetPOIReviewsService(ctx, 1001, map_models.GetPOIReviewsInput{POIID: 5001})
	require.NoError(t, err)
	require.Len(t, getOut2.Reviews, 1)
	assert.Equal(t, "Beaucoup de monde", getOut2.Reviews[0].Content)
	assert.Equal(t, "bob", getOut2.Reviews[0].AuthorUsername)

	// 3. User 1001 updates their rating (5 -> 1) and adds text (1 review per user constraint)
	out1Upd, err := map_service.CreatePOIReviewService(ctx, 1001, map_models.CreatePOIReviewInput{
		POIID:   5001,
		Rating:  1,
		Content: "Trop cher finalement",
	})
	require.NoError(t, err)
	assert.True(t, out1Upd.IsUpdate)
	assert.Equal(t, out1.Review.ID, out1Upd.Review.ID)
	assert.InDelta(t, 2.0, out1Upd.POIRating, 0.0001) // (1 + 3) / 2 = 2.0
	assert.Equal(t, 2, out1Upd.POICommentCount)       // Count stays 2!

	// Now both text reviews are returned
	getOut3, err := map_service.GetPOIReviewsService(ctx, 1001, map_models.GetPOIReviewsInput{POIID: 5001})
	require.NoError(t, err)
	require.Len(t, getOut3.Reviews, 2)

	// 4. User 1001 deletes their review (Soft Delete) -> average returns cleanly to 3.0, count=1
	delOut, err := map_service.DeletePOIReviewService(ctx, 1001, map_models.DeletePOIReviewInput{POIID: 5001})
	require.NoError(t, err)
	assert.True(t, delOut.Deleted)
	assert.InDelta(t, 3.0, delOut.POIRating, 0.0001)
	assert.Equal(t, 1, delOut.POICommentCount)

	// Verify only User 1002 remains in GetPOIReviewsService
	getOut4, err := map_service.GetPOIReviewsService(ctx, 1001, map_models.GetPOIReviewsInput{POIID: 5001})
	require.NoError(t, err)
	require.Len(t, getOut4.Reviews, 1)
	assert.Equal(t, int64(1002), getOut4.Reviews[0].UserID)

	// 5. Verify EntityPOIReview events were enqueued cleanly to Redis (and NOT EntityPOI full updates)
	var reviewEventCount, reviewSoftDeleteCount, poiFullUpdateCount int
	for _, evt := range test.ReadWriteBehindEvents(t, srv) {
		if evt.Type == redis.EntityPOIReview {
			reviewEventCount++
			if evt.Action == redis.ActionDelete {
				reviewSoftDeleteCount++
				payloadMap, ok := evt.Payload.(map[string]any)
				require.True(t, ok)
				assert.Equal(t, json.Number("-1"), payloadMap["visibility"])
			}
		} else if evt.Type == redis.EntityPOI {
			poiFullUpdateCount++
		}
	}
	assert.Equal(t, 4, reviewEventCount)      // 3 creates/updates + 1 soft delete
	assert.Equal(t, 1, reviewSoftDeleteCount) // 1 soft delete with visibility=-1
	assert.Equal(t, 0, poiFullUpdateCount)    // NEVER update entire POIPayload in DB!

	// 6. Error cases
	_, errNotFound := map_service.DeletePOIReviewService(ctx, 1001, map_models.DeletePOIReviewInput{POIID: 5001})
	var appErr1 *numan_error.AppError
	require.ErrorAs(t, errNotFound, &appErr1)
	assert.Equal(t, http.StatusNotFound, appErr1.HTTPStatus)

	_, errBadPOI := map_service.CreatePOIReviewService(ctx, 1001, map_models.CreatePOIReviewInput{POIID: 999999, Rating: 5})
	var appErr2 *numan_error.AppError
	require.ErrorAs(t, errBadPOI, &appErr2)
	assert.Equal(t, http.StatusNotFound, appErr2.HTTPStatus)

	// Soft-deleted POI cannot be reviewed or fetched for reviews
	require.NoError(t, object_cache_service.SetPOIInObjectCache(ctx, map_models.POIPayload{
		ID:         5099,
		Type:       1,
		Title:      "POI Supprimé",
		Latitude:   48.86,
		Longitude:  2.33,
		Visibility: variables.POIVisibilitySoftDeleted,
	}))
	_, errDeletedPOIReview := map_service.CreatePOIReviewService(ctx, 1001, map_models.CreatePOIReviewInput{POIID: 5099, Rating: 5})
	var appErr3 *numan_error.AppError
	require.ErrorAs(t, errDeletedPOIReview, &appErr3)
	assert.Equal(t, http.StatusNotFound, appErr3.HTTPStatus)

	_, errDeletedPOIGet := map_service.GetPOIReviewsService(ctx, 1001, map_models.GetPOIReviewsInput{POIID: 5099})
	var appErr4 *numan_error.AppError
	require.ErrorAs(t, errDeletedPOIGet, &appErr4)
	assert.Equal(t, http.StatusNotFound, appErr4.HTTPStatus)
}

func TestPOIReviewService_PropagatesCacheErrorWithoutDoubleWrapping(t *testing.T) {
	srv := test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(1))
	ctx := context.Background()

	// Force GET failure so getPOIWithFallback distinguishes non-404 cache error via numan_error.AsAppError.
	srv.SetFailCmd("GET", numan_error.New("redis get unavailable"))

	_, err := map_service.CreatePOIReviewService(ctx, 1001, map_models.CreatePOIReviewInput{
		POIID:  5001,
		Rating: 5,
	})
	require.Error(t, err)

	appErr, ok := numan_error.AsAppError(err)
	require.True(t, ok)
	assert.Equal(t, http.StatusInternalServerError, appErr.HTTPStatus)
	assert.Equal(t, numan_error.CodeCacheError, appErr.Code)
	nestedErr, nested := numan_error.AsAppError(appErr.Unwrap())
	assert.False(t, nested, "cache AppError must not be double-wrapped")
	assert.Nil(t, nestedErr)
}

func TestGetPOIReviewsService_L3FallbackRehydrateAndPartialSelfHeal(t *testing.T) {
	_ = test.SetupTestRedis(t)
	require.NoError(t, pkg.InitSnowflake(1))
	ctx := context.Background()
	now := domain.NowMillis()

	require.NoError(t, redis.UsersLite.SetObject(ctx, int64(1001), lite_models.UserLiteRequest{ID: 1001, Username: "alice"}))
	require.NoError(t, redis.UsersLite.SetObject(ctx, int64(1002), lite_models.UserLiteRequest{ID: 1002, Username: "bob"}))

	poiCols := []string{
		"id", "type", "title", "description", "latitude", "longitude", "address",
		"phone", "website", "rating", "comment_count", "media_ids",
		"google_maps_link", "apple_maps_link", "visibility", "created_at", "updated_at",
	}
	revCols := []string{
		"id", "poi_id", "user_id", "rating", "content", "visibility", "created_at", "updated_at",
	}

	var pgCalls atomic.Int32
	test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
		pgCalls.Add(1)
		if strings.Contains(query, "content.func_get_pois_by_ids") {
			return test.NewMockRows(poiCols, [][]driver.Value{
				{
					int64(7001), int64(1), "Tour Montparnasse", "Vue panoramique", 48.8421, 2.3219, "Paris",
					nil, nil, 4.5, int64(2), "{}", nil, nil, int64(0), now, now,
				},
			}), nil
		}
		if strings.Contains(query, "content.func_get_poi_reviews_paginated") {
			return test.NewMockRows(revCols, [][]driver.Value{
				{int64(9002), int64(7001), int64(1002), int64(4), "Vue superbe !", int64(0), now, now},
				{int64(9001), int64(7001), int64(1001), int64(5), "Très agréable", int64(0), now - 1000, now - 1000},
			}), nil
		}
		if strings.Contains(query, "content.func_get_poi_reviews_by_ids") {
			return test.NewMockRows(revCols, [][]driver.Value{
				{int64(9001), int64(7001), int64(1001), int64(5), "Très agréable", int64(0), now - 1000, now - 1000},
			}), nil
		}
		return test.NewMockRows(revCols, nil), nil
	}, nil)

	// 1. Cold L1 -> parallel L3 POI + Reviews fetch -> single-pass L1 rehydration
	out1, err := map_service.GetPOIReviewsService(ctx, 1001, map_models.GetPOIReviewsInput{POIID: 7001, Limit: 20, Offset: 0})
	require.NoError(t, err)
	require.Len(t, out1.Reviews, 2)
	assert.Equal(t, int64(9002), out1.Reviews[0].ID)
	assert.Equal(t, "bob", out1.Reviews[0].AuthorUsername)
	assert.Equal(t, int64(9001), out1.Reviews[1].ID)
	assert.Equal(t, "alice", out1.Reviews[1].AuthorUsername)
	assert.Equal(t, int32(2), pgCalls.Load())

	// 2. Second call hits L1 completely (0 PG calls!)
	out2, err := map_service.GetPOIReviewsService(ctx, 1001, map_models.GetPOIReviewsInput{POIID: 7001, Limit: 20, Offset: 0})
	require.NoError(t, err)
	require.Len(t, out2.Reviews, 2)
	assert.Equal(t, int32(2), pgCalls.Load())

	// 3. Partial L1 object miss self-heals via FuncGetPOIReviewsByIDs preserving exact ZSET order
	require.NoError(t, object_cache_service.DeletePOIReviewFromObjectCache(ctx, 9001))
	out3, err := map_service.GetPOIReviewsService(ctx, 1001, map_models.GetPOIReviewsInput{POIID: 7001, Limit: 20, Offset: 0})
	require.NoError(t, err)
	require.Len(t, out3.Reviews, 2)
	assert.Equal(t, int64(9002), out3.Reviews[0].ID)
	assert.Equal(t, int64(9001), out3.Reviews[1].ID)
	assert.Equal(t, int32(3), pgCalls.Load())

	// 4. Cold L1 for non-existent POI -> 404 NotFound
	test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
		if strings.Contains(query, "content.func_get_pois_by_ids") {
			return test.NewMockRows(poiCols, nil), nil
		}
		return test.NewMockRows(revCols, nil), nil
	}, nil)
	_, errMissing := map_service.GetPOIReviewsService(ctx, 1001, map_models.GetPOIReviewsInput{POIID: 7999, Limit: 20, Offset: 0})
	var appErr *numan_error.AppError
	require.ErrorAs(t, errMissing, &appErr)
	assert.Equal(t, http.StatusNotFound, appErr.HTTPStatus)
}
