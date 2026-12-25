package map_handlers_benchmark_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/map_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/map_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/gin-gonic/gin"
	"github.com/lib/pq"
	"github.com/stretchr/testify/require"
)

func stressMapBenchmarks() []test.StressBenchEntry {
	return []test.StressBenchEntry{
		{Name: "BenchmarkStressGetPOIsInBBox_Redis", Route: "POST /map/poi/get", Mode: test.StressModeRedis, Volume: "200 POIs", Fn: BenchmarkStressGetPOIsInBBox_Redis},
		{Name: "BenchmarkStressGetPOIsInBBox_Mongo", Route: "POST /map/poi/get", Mode: test.StressModeMongo, Volume: "200 POIs", Fn: BenchmarkStressGetPOIsInBBox_Mongo},
		{Name: "BenchmarkStressGetPOIsInBBox_Postgres", Route: "POST /map/poi/get", Mode: test.StressModePostgres, Volume: "200 POIs", Fn: BenchmarkStressGetPOIsInBBox_Postgres},

		{Name: "BenchmarkStressSetPOIReview_Redis", Route: "POST /map/poi/review/set", Mode: test.StressModeRedis, Volume: "100 reviews", Fn: BenchmarkStressSetPOIReview_Redis},
		{Name: "BenchmarkStressSetPOIReview_Mongo", Route: "POST /map/poi/review/set", Mode: test.StressModeMongo, Volume: "100 reviews", Fn: BenchmarkStressSetPOIReview_Mongo},
		{Name: "BenchmarkStressSetPOIReview_Postgres", Route: "POST /map/poi/review/set", Mode: test.StressModePostgres, Volume: "100 reviews", Fn: BenchmarkStressSetPOIReview_Postgres},

		{Name: "BenchmarkStressGetPOIReviews_Redis", Route: "POST /map/poi/review/get", Mode: test.StressModeRedis, Volume: "100 reviews", Fn: BenchmarkStressGetPOIReviews_Redis},
		{Name: "BenchmarkStressGetPOIReviews_Mongo", Route: "POST /map/poi/review/get", Mode: test.StressModeMongo, Volume: "100 reviews", Fn: BenchmarkStressGetPOIReviews_Mongo},
		{Name: "BenchmarkStressGetPOIReviews_Postgres", Route: "POST /map/poi/review/get", Mode: test.StressModePostgres, Volume: "100 reviews", Fn: BenchmarkStressGetPOIReviews_Postgres},

		{Name: "BenchmarkStressDeletePOIReview_Redis", Route: "DELETE /map/poi/review/delete", Mode: test.StressModeRedis, Volume: "100 reviews", Fn: BenchmarkStressDeletePOIReview_Redis},
		{Name: "BenchmarkStressDeletePOIReview_Mongo", Route: "DELETE /map/poi/review/delete", Mode: test.StressModeMongo, Volume: "100 reviews", Fn: BenchmarkStressDeletePOIReview_Mongo},
		{Name: "BenchmarkStressDeletePOIReview_Postgres", Route: "DELETE /map/poi/review/delete", Mode: test.StressModePostgres, Volume: "100 reviews", Fn: BenchmarkStressDeletePOIReview_Postgres},
	}
}

func BenchmarkStressGetPOIsInBBox_Redis(b *testing.B) { runGetPOIsStress(b, test.StressModeRedis) }
func BenchmarkStressGetPOIsInBBox_Mongo(b *testing.B) { runGetPOIsStress(b, test.StressModeMongo) }
func BenchmarkStressGetPOIsInBBox_Postgres(b *testing.B) {
	runGetPOIsStress(b, test.StressModePostgres)
}
func BenchmarkStressSetPOIReview_Redis(b *testing.B) { runSetPOIReviewStress(b, test.StressModeRedis) }
func BenchmarkStressSetPOIReview_Mongo(b *testing.B) { runSetPOIReviewStress(b, test.StressModeMongo) }
func BenchmarkStressSetPOIReview_Postgres(b *testing.B) {
	runSetPOIReviewStress(b, test.StressModePostgres)
}
func BenchmarkStressGetPOIReviews_Redis(b *testing.B) {
	runGetPOIReviewsStress(b, test.StressModeRedis)
}
func BenchmarkStressGetPOIReviews_Mongo(b *testing.B) {
	runGetPOIReviewsStress(b, test.StressModeMongo)
}
func BenchmarkStressGetPOIReviews_Postgres(b *testing.B) {
	runGetPOIReviewsStress(b, test.StressModePostgres)
}
func BenchmarkStressDeletePOIReview_Redis(b *testing.B) {
	runDeletePOIReviewStress(b, test.StressModeRedis)
}
func BenchmarkStressDeletePOIReview_Mongo(b *testing.B) {
	runDeletePOIReviewStress(b, test.StressModeMongo)
}
func BenchmarkStressDeletePOIReview_Postgres(b *testing.B) {
	runDeletePOIReviewStress(b, test.StressModePostgres)
}

func seedPOIsAndReviewsPG(b *testing.B, ctx context.Context, env *test.RealBenchEnv, ds *test.StressDataset) {
	b.Helper()
	tx, err := env.Postgres.BeginTx(ctx, nil)
	require.NoError(b, err)
	defer func() { _ = tx.Rollback() }()

	_, err = tx.ExecContext(ctx, `TRUNCATE TABLE content.poi_reviews, content.pois CASCADE`)
	require.NoError(b, err)

	stmtPOIs, err := tx.PrepareContext(ctx, pq.CopyInSchema("content", "pois",
		"id", "type", "title", "description", "latitude", "longitude", "address",
		"rating", "comment_count", "media_ids", "visibility", "created_at", "updated_at",
	))
	require.NoError(b, err)
	for _, p := range ds.POIs {
		_, err = stmtPOIs.ExecContext(ctx,
			p.ID, p.Type, p.Title, p.Description, p.Latitude, p.Longitude, p.Address,
			4.5, len(ds.HotPOIReviews), pq.Array([]int64{}), 0, ds.NowMs, ds.NowMs,
		)
		require.NoError(b, err)
	}
	_, err = stmtPOIs.ExecContext(ctx)
	require.NoError(b, err)
	require.NoError(b, stmtPOIs.Close())

	stmtReviews, err := tx.PrepareContext(ctx, pq.CopyInSchema("content", "poi_reviews",
		"id", "poi_id", "user_id", "rating", "content", "visibility", "created_at", "updated_at",
	))
	require.NoError(b, err)
	seen := make(map[[2]int64]struct{}, len(ds.HotPOIReviews))
	for i, rv := range ds.HotPOIReviews {
		uid := rv.UserID
		if i < len(ds.Users) {
			uid = ds.Users[i].Lite.ID
		}
		pair := [2]int64{rv.POIID, uid}
		if _, dup := seen[pair]; dup {
			continue
		}
		seen[pair] = struct{}{}
		rating := rv.Rating
		if rating < 1 || rating > 5 {
			rating = 5
		}
		vis := rv.Visibility
		if vis != -1 && vis != 0 {
			vis = 0
		}
		_, err = stmtReviews.ExecContext(ctx,
			rv.ID, rv.POIID, uid, rating, rv.Content, vis, rv.CreatedAt, rv.UpdatedAt,
		)
		require.NoError(b, err)
	}
	_, err = stmtReviews.ExecContext(ctx)
	require.NoError(b, err)
	require.NoError(b, stmtReviews.Close())

	require.NoError(b, tx.Commit())
}

func runGetPOIsStress(b *testing.B, mode string) {
	b.Helper()
	gin.SetMode(gin.TestMode)
	env := test.SetupRealBenchEnvTB(b)
	require.NoError(b, pkg.InitSnowflake(1))
	ctx := context.Background()
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	env.SeedRealDataset(b, ctx, ds)
	seedPOIsAndReviewsPG(b, ctx, env, ds)

	switch mode {
	case test.StressModeRedis:
		for _, p := range ds.POIs {
			p.Rating = 4.5
			p.CreatedAt = ds.NowMs
			p.UpdatedAt = ds.NowMs
			require.NoError(b, object_cache_service.SetPOIInObjectCache(ctx, p))
		}
	case test.StressModePostgres:
		require.NoError(b, env.CleanMongo(ctx))
	}

	r := gin.New()
	r.POST("/map/poi/get", func(c *gin.Context) {
		c.Set("userID", ds.PrimaryUserID)
		map_handlers.GetPOIsInBBoxHandler(c)
	})
	payload, _ := json.Marshal(map_models.GetPoisInBBoxInput{SWLat: 48.80, SWLng: 2.25, NELat: 48.95, NELng: 2.45})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		test.ResetL1ForFallback(b, mode, nil)
		req := httptest.NewRequest(http.MethodPost, "/map/poi/get", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("mode=%s expected 200, got %d: %s", mode, w.Code, w.Body.String())
		}
	}
}

func runSetPOIReviewStress(b *testing.B, mode string) {
	b.Helper()
	gin.SetMode(gin.TestMode)
	env := test.SetupRealBenchEnvTB(b)
	require.NoError(b, pkg.InitSnowflake(1))
	ctx := context.Background()
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	env.SeedRealDataset(b, ctx, ds)
	seedPOIsAndReviewsPG(b, ctx, env, ds)

	switch mode {
	case test.StressModeRedis:
		ds.SeedUsersL1(b, ctx, 0)
		for _, p := range ds.POIs {
			require.NoError(b, object_cache_service.SetPOIInObjectCache(ctx, p))
		}
	case test.StressModePostgres:
		require.NoError(b, env.CleanMongo(ctx))
	}

	r := gin.New()
	r.POST("/map/poi/review/set", func(c *gin.Context) {
		c.Set("userID", ds.PrimaryUserID)
		map_handlers.SetPOIReviewHandler(c)
	})
	payload, _ := json.Marshal(map_models.CreatePOIReviewInput{
		POIID:   ds.HotPOIID,
		Rating:  5,
		Content: "Superbe lieu validé sous charge !",
	})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		test.ResetL1ForFallback(b, mode, nil)
		req := httptest.NewRequest(http.MethodPost, "/map/poi/review/set", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("mode=%s expected 200, got %d: %s", mode, w.Code, w.Body.String())
		}
	}
}

func runGetPOIReviewsStress(b *testing.B, mode string) {
	b.Helper()
	gin.SetMode(gin.TestMode)
	env := test.SetupRealBenchEnvTB(b)
	require.NoError(b, pkg.InitSnowflake(1))
	ctx := context.Background()
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	env.SeedRealDataset(b, ctx, ds)
	seedPOIsAndReviewsPG(b, ctx, env, ds)

	switch mode {
	case test.StressModeRedis:
		ds.SeedUsersL1(b, ctx, 0)
		require.NoError(b, object_cache_service.SetPOIInObjectCache(ctx, ds.POIs[0]))
		for _, rv := range ds.HotPOIReviews {
			require.NoError(b, object_cache_service.SetPOIReviewInObjectCache(ctx, rv))
		}
	case test.StressModePostgres:
		require.NoError(b, env.CleanMongo(ctx))
	}

	r := gin.New()
	r.POST("/map/poi/review/get", func(c *gin.Context) {
		c.Set("userID", ds.PrimaryUserID)
		map_handlers.GetPOIReviewsHandler(c)
	})
	payload, _ := json.Marshal(map_models.GetPOIReviewsInput{
		POIID:  ds.HotPOIID,
		Limit:  50,
		Offset: 0,
	})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		test.ResetL1ForFallback(b, mode, nil)
		req := httptest.NewRequest(http.MethodPost, "/map/poi/review/get", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("mode=%s expected 200, got %d: %s", mode, w.Code, w.Body.String())
		}
	}
}

func runDeletePOIReviewStress(b *testing.B, mode string) {
	b.Helper()
	gin.SetMode(gin.TestMode)
	env := test.SetupRealBenchEnvTB(b)
	require.NoError(b, pkg.InitSnowflake(1))
	ctx := context.Background()
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	env.SeedRealDataset(b, ctx, ds)
	seedPOIsAndReviewsPG(b, ctx, env, ds)

	switch mode {
	case test.StressModeRedis:
		ds.SeedUsersL1(b, ctx, 0)
		require.NoError(b, object_cache_service.SetPOIInObjectCache(ctx, ds.POIs[0]))
	case test.StressModePostgres:
		require.NoError(b, env.CleanMongo(ctx))
	}

	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("userID", ds.PrimaryUserID)
		c.Next()
	})
	r.POST("/map/poi/review/set", map_handlers.SetPOIReviewHandler)
	r.DELETE("/map/poi/review/delete", map_handlers.DeletePOIReviewHandler)

	setPayload, _ := json.Marshal(map_models.CreatePOIReviewInput{
		POIID:   ds.HotPOIID,
		Rating:  5,
		Content: "Avis à supprimer sous charge",
	})
	delPayload, _ := json.Marshal(map_models.DeletePOIReviewInput{POIID: ds.HotPOIID})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		reqInit := httptest.NewRequest(http.MethodPost, "/map/poi/review/set", bytes.NewReader(setPayload))
		reqInit.Header.Set("Content-Type", "application/json")
		wInit := httptest.NewRecorder()
		r.ServeHTTP(wInit, reqInit)
		b.StartTimer()

		test.ResetL1ForFallback(b, mode, nil)
		req := httptest.NewRequest(http.MethodDelete, "/map/poi/review/delete", bytes.NewReader(delPayload))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("mode=%s expected 200, got %d: %s", mode, w.Code, w.Body.String())
		}
	}
}
