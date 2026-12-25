package saved_handlers_benchmark_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/saved_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/saved_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

const (
	stressSavedPoolSize  = 150
	stressSavedPageLimit = 30
)

func newSavedStressRouter(uid int64) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("trace_id", "bench-stress-saved")
		c.Set("userID", uid)
		c.Next()
	})
	r.POST("/saved/get", saved_handlers.GetSavedPostsHandler)
	r.POST("/saved/set", saved_handlers.SavePostHandler)
	r.DELETE("/saved/delete", saved_handlers.UnsavePostHandler)
	return r
}

func stressSavedBenchmarks() []test.StressBenchEntry {
	pageVol := fmt.Sprintf("%d/%d saved", stressSavedPageLimit, stressSavedPoolSize)
	poolVol := fmt.Sprintf("%d saved", stressSavedPoolSize)
	return []test.StressBenchEntry{
		{Name: "BenchmarkStressGetSavedPosts_Redis", Route: "POST /saved/get", Mode: test.StressModeRedis, Volume: pageVol, Fn: BenchmarkStressGetSavedPosts_Redis},
		{Name: "BenchmarkStressGetSavedPosts_Mongo", Route: "POST /saved/get", Mode: test.StressModeMongo, Volume: pageVol, Fn: BenchmarkStressGetSavedPosts_Mongo},
		{Name: "BenchmarkStressGetSavedPosts_Postgres", Route: "POST /saved/get", Mode: test.StressModePostgres, Volume: pageVol, Fn: BenchmarkStressGetSavedPosts_Postgres},

		{Name: "BenchmarkStressSavePost_Redis", Route: "POST /saved/set", Mode: test.StressModeRedis, Volume: poolVol, Fn: BenchmarkStressSavePost_Redis},
		{Name: "BenchmarkStressSavePost_Mongo", Route: "POST /saved/set", Mode: test.StressModeMongo, Volume: poolVol, Fn: BenchmarkStressSavePost_Mongo},
		{Name: "BenchmarkStressSavePost_Postgres", Route: "POST /saved/set", Mode: test.StressModePostgres, Volume: poolVol, Fn: BenchmarkStressSavePost_Postgres},

		{Name: "BenchmarkStressUnsavePost_Redis", Route: "DELETE /saved/delete", Mode: test.StressModeRedis, Volume: poolVol, Fn: BenchmarkStressUnsavePost_Redis},
		{Name: "BenchmarkStressUnsavePost_Mongo", Route: "DELETE /saved/delete", Mode: test.StressModeMongo, Volume: poolVol, Fn: BenchmarkStressUnsavePost_Mongo},
		{Name: "BenchmarkStressUnsavePost_Postgres", Route: "DELETE /saved/delete", Mode: test.StressModePostgres, Volume: poolVol, Fn: BenchmarkStressUnsavePost_Postgres},
	}
}

func runStressGetSavedPosts(b *testing.B, mode string) {
	env := test.SetupRealBenchEnvTB(b)
	ctx := context.Background()
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	env.SeedRealDataset(b, ctx, ds)

	posts := ds.Posts[:min(stressSavedPoolSize, len(ds.Posts))]
	switch mode {
	case test.StressModeRedis:
		for i, p := range posts {
			require.NoError(b, object_cache_service.AddSavedToZSET(ctx, ds.PrimaryUserID, p.ID, float64(ds.NowMs-int64(i*1000))))
		}
	case test.StressModePostgres:
		require.NoError(b, env.CleanMongo(ctx))
	}

	r := newSavedStressRouter(ds.PrimaryUserID)
	payload, _ := json.Marshal(saved_models.GetSavedInput{Limit: stressSavedPageLimit, Offset: 0})
	restorePrereqs := func() { ds.SeedUsersL1(b, ctx, stressSavedPoolSize) }

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		test.ResetL1ForFallback(b, mode, restorePrereqs)
		req := httptest.NewRequest(http.MethodPost, "/saved/get", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("[%s] expected 200, got %d: %s", mode, w.Code, w.Body.String())
		}
	}
}

func runStressSavePost(b *testing.B, mode string) {
	env := test.SetupRealBenchEnvTB(b)
	require.NoError(b, pkg.InitSnowflake(1))
	ctx := context.Background()
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	env.SeedRealDataset(b, ctx, ds)
	target := ds.Posts[1]

	if mode == test.StressModePostgres {
		require.NoError(b, env.CleanMongo(ctx))
	}

	r := newSavedStressRouter(ds.PrimaryUserID)
	payload := []byte(fmt.Sprintf(`{"post_id":%d}`, target.ID))
	restorePrereqs := func() { _ = object_cache_service.SetPostInObjectCache(ctx, target) }

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		test.ResetL1ForFallback(b, mode, restorePrereqs)
		req := httptest.NewRequest(http.MethodPost, "/saved/set", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("[%s] expected 200, got %d: %s", mode, w.Code, w.Body.String())
		}
	}
}

func runStressUnsavePost(b *testing.B, mode string) {
	env := test.SetupRealBenchEnvTB(b)
	require.NoError(b, pkg.InitSnowflake(1))
	ctx := context.Background()
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	env.SeedRealDataset(b, ctx, ds)
	posts := ds.Posts[:min(stressSavedPoolSize, len(ds.Posts))]
	target := posts[1]

	switch mode {
	case test.StressModeRedis:
		for i, p := range posts {
			require.NoError(b, object_cache_service.AddSavedToZSET(ctx, ds.PrimaryUserID, p.ID, float64(ds.NowMs-int64(i*1000))))
		}
	case test.StressModePostgres:
		require.NoError(b, env.CleanMongo(ctx))
	}

	r := newSavedStressRouter(ds.PrimaryUserID)
	payload := []byte(fmt.Sprintf(`{"post_id":%d}`, target.ID))
	restorePrereqs := func() { _ = object_cache_service.SetPostInObjectCache(ctx, target) }

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if mode == test.StressModeRedis {
			b.StopTimer()
			_ = object_cache_service.AddSavedToZSET(ctx, ds.PrimaryUserID, target.ID, float64(ds.NowMs))
			b.StartTimer()
		} else {
			test.ResetL1ForFallback(b, mode, restorePrereqs)
		}
		req := httptest.NewRequest(http.MethodDelete, "/saved/delete", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("[%s] expected 200, got %d: %s", mode, w.Code, w.Body.String())
		}
	}
}

func BenchmarkStressGetSavedPosts_Redis(b *testing.B) {
	runStressGetSavedPosts(b, test.StressModeRedis)
}
func BenchmarkStressGetSavedPosts_Mongo(b *testing.B) {
	runStressGetSavedPosts(b, test.StressModeMongo)
}
func BenchmarkStressGetSavedPosts_Postgres(b *testing.B) {
	runStressGetSavedPosts(b, test.StressModePostgres)
}
func BenchmarkStressSavePost_Redis(b *testing.B)    { runStressSavePost(b, test.StressModeRedis) }
func BenchmarkStressSavePost_Mongo(b *testing.B)    { runStressSavePost(b, test.StressModeMongo) }
func BenchmarkStressSavePost_Postgres(b *testing.B) { runStressSavePost(b, test.StressModePostgres) }
func BenchmarkStressUnsavePost_Redis(b *testing.B)  { runStressUnsavePost(b, test.StressModeRedis) }
func BenchmarkStressUnsavePost_Mongo(b *testing.B)  { runStressUnsavePost(b, test.StressModeMongo) }
func BenchmarkStressUnsavePost_Postgres(b *testing.B) {
	runStressUnsavePost(b, test.StressModePostgres)
}
