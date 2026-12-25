package repost_handlers_benchmark_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/repost_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/post_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/repost_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

const (
	stressRepostPoolSize  = 150
	stressRepostPageLimit = 30
)

func newRepostStressRouter(actorID int64) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("userID", actorID)
		c.Next()
	})
	r.POST("/repost/set", repost_handlers.CreateRepostHandler)
	r.POST("/repost/delete", repost_handlers.DeleteRepostHandler)
	r.POST("/repost/user/get", repost_handlers.GetUserRepostsHandler)
	return r
}

func buildRepostSet(ds *test.StressDataset, actorID int64, count int) ([]post_models.PostPayload, []repost_models.RepostPayload) {
	posts := make([]post_models.PostPayload, count)
	reposts := make([]repost_models.RepostPayload, count)
	for i := 0; i < count; i++ {
		p := ds.Posts[i]
		p.CommentCount = 0
		posts[i] = p
		reposts[i] = repost_models.RepostPayload{
			ID:             int64(800001 + i),
			UserID:         actorID,
			OriginalPostID: p.ID,
			CreatedAt:      ds.NowMs - int64(i*1000),
		}
	}
	return posts, reposts
}

func stressRepostBenchmarks() []test.StressBenchEntry {
	pageVol := fmt.Sprintf("%d/%d reposts", stressRepostPageLimit, stressRepostPoolSize)
	poolVol := fmt.Sprintf("%d reposts", stressRepostPoolSize)
	return []test.StressBenchEntry{
		{Name: "BenchmarkStressCreateRepost_Redis", Route: "POST /repost/set", Mode: test.StressModeRedis, Volume: poolVol, Fn: BenchmarkStressCreateRepost_Redis},
		{Name: "BenchmarkStressCreateRepost_Mongo", Route: "POST /repost/set", Mode: test.StressModeMongo, Volume: poolVol, Fn: BenchmarkStressCreateRepost_Mongo},
		{Name: "BenchmarkStressCreateRepost_Postgres", Route: "POST /repost/set", Mode: test.StressModePostgres, Volume: poolVol, Fn: BenchmarkStressCreateRepost_Postgres},

		{Name: "BenchmarkStressDeleteRepost_Redis", Route: "POST /repost/delete", Mode: test.StressModeRedis, Volume: poolVol, Fn: BenchmarkStressDeleteRepost_Redis},
		{Name: "BenchmarkStressDeleteRepost_Mongo", Route: "POST /repost/delete", Mode: test.StressModeMongo, Volume: poolVol, Fn: BenchmarkStressDeleteRepost_Mongo},
		{Name: "BenchmarkStressDeleteRepost_Postgres", Route: "POST /repost/delete", Mode: test.StressModePostgres, Volume: poolVol, Fn: BenchmarkStressDeleteRepost_Postgres},

		{Name: "BenchmarkStressGetUserReposts_Redis", Route: "POST /repost/user/get", Mode: test.StressModeRedis, Volume: pageVol, Fn: BenchmarkStressGetUserReposts_Redis},
		{Name: "BenchmarkStressGetUserReposts_Mongo", Route: "POST /repost/user/get", Mode: test.StressModeMongo, Volume: pageVol, Fn: BenchmarkStressGetUserReposts_Mongo},
		{Name: "BenchmarkStressGetUserReposts_Postgres", Route: "POST /repost/user/get", Mode: test.StressModePostgres, Volume: pageVol, Fn: BenchmarkStressGetUserReposts_Postgres},
	}
}

func runStressCreateRepost(b *testing.B, mode string) {
	env := test.SetupRealBenchEnvTB(b)
	require.NoError(b, pkg.InitSnowflake(1))
	ctx := context.Background()
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	env.SeedRealDataset(b, ctx, ds)
	actorID := ds.Users[1].Lite.ID
	posts, _ := buildRepostSet(ds, actorID, stressRepostPoolSize)
	targetPost := posts[0]

	restorePrereqs := func() {
		ds.SeedUsersL1(b, ctx, 5)
	}

	switch mode {
	case test.StressModeRedis:
		ds.SeedUsersL1(b, ctx, stressRepostPoolSize)
		for _, p := range posts {
			require.NoError(b, object_cache_service.SetPostInObjectCache(ctx, p))
		}
	case test.StressModePostgres:
		require.NoError(b, env.CleanMongo(ctx))
	}

	r := newRepostStressRouter(actorID)
	payload, _ := json.Marshal(repost_models.CreateRepostInput{PostID: targetPost.ID})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		test.ResetL1ForFallback(b, mode, restorePrereqs)

		req := httptest.NewRequest(http.MethodPost, "/repost/set", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code < 200 || w.Code >= 300 {
			b.Fatalf("[%s] expected 2xx, got %d: %s", mode, w.Code, w.Body.String())
		}
		if mode == test.StressModeRedis {
			b.StopTimer()
			delReq := httptest.NewRequest(http.MethodPost, "/repost/delete", bytes.NewReader(payload))
			delReq.Header.Set("Content-Type", "application/json")
			r.ServeHTTP(httptest.NewRecorder(), delReq)
			b.StartTimer()
		}
	}
}

func runStressDeleteRepost(b *testing.B, mode string) {
	env := test.SetupRealBenchEnvTB(b)
	require.NoError(b, pkg.InitSnowflake(1))
	ctx := context.Background()
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	env.SeedRealDataset(b, ctx, ds)
	actorID := ds.Users[1].Lite.ID
	posts, reposts := buildRepostSet(ds, actorID, stressRepostPoolSize)
	targetPost := posts[0]
	targetRepost := reposts[0]

	switch mode {
	case test.StressModeRedis:
		ds.SeedUsersL1(b, ctx, stressRepostPoolSize)
		for i := range posts {
			require.NoError(b, object_cache_service.SetPostInObjectCache(ctx, posts[i]))
			require.NoError(b, cache_service.SetRepostInObjectCache(ctx, reposts[i]))
			require.NoError(b, cache_service.AddRepostToUserIndex(ctx, actorID, reposts[i].ID, posts[i].ID, reposts[i].CreatedAt))
		}
	case test.StressModePostgres:
		require.NoError(b, env.CleanMongo(ctx))
	}

	r := newRepostStressRouter(actorID)
	payload, _ := json.Marshal(repost_models.DeleteRepostInput{PostID: targetPost.ID})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if mode == test.StressModeRedis {
			b.StopTimer()
			require.NoError(b, cache_service.SetRepostInObjectCache(ctx, targetRepost))
			require.NoError(b, cache_service.AddRepostToUserIndex(ctx, actorID, targetRepost.ID, targetPost.ID, targetRepost.CreatedAt))
			b.StartTimer()
		} else {
			test.ResetL1ForFallback(b, mode, nil)
		}

		req := httptest.NewRequest(http.MethodPost, "/repost/delete", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code < 200 || w.Code >= 300 {
			b.Fatalf("[%s] expected 2xx, got %d: %s", mode, w.Code, w.Body.String())
		}
	}
}

func runStressGetUserReposts(b *testing.B, mode string) {
	env := test.SetupRealBenchEnvTB(b)
	ctx := context.Background()
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	env.SeedRealDataset(b, ctx, ds)
	actorID := ds.Users[1].Lite.ID
	posts, reposts := buildRepostSet(ds, actorID, stressRepostPoolSize)

	restorePrereqs := func() {
		ds.SeedUsersL1(b, ctx, stressRepostPoolSize)
	}

	switch mode {
	case test.StressModeRedis:
		restorePrereqs()
		for i := range posts {
			require.NoError(b, object_cache_service.SetPostInObjectCache(ctx, posts[i]))
			require.NoError(b, cache_service.SetRepostInObjectCache(ctx, reposts[i]))
			require.NoError(b, cache_service.AddRepostToUserIndex(ctx, actorID, reposts[i].ID, posts[i].ID, reposts[i].CreatedAt))
		}
	case test.StressModePostgres:
		require.NoError(b, env.CleanMongo(ctx))
	}

	r := newRepostStressRouter(actorID)
	payload, _ := json.Marshal(repost_models.GetUserRepostsInput{
		TargetUserID: actorID,
		Limit:        stressRepostPageLimit,
		Offset:       0,
	})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		test.ResetL1ForFallback(b, mode, restorePrereqs)

		req := httptest.NewRequest(http.MethodPost, "/repost/user/get", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("[%s] expected 200, got %d: %s", mode, w.Code, w.Body.String())
		}
	}
}

func BenchmarkStressCreateRepost_Redis(b *testing.B) {
	runStressCreateRepost(b, test.StressModeRedis)
}
func BenchmarkStressCreateRepost_Mongo(b *testing.B) {
	runStressCreateRepost(b, test.StressModeMongo)
}
func BenchmarkStressCreateRepost_Postgres(b *testing.B) {
	runStressCreateRepost(b, test.StressModePostgres)
}

func BenchmarkStressDeleteRepost_Redis(b *testing.B) {
	runStressDeleteRepost(b, test.StressModeRedis)
}
func BenchmarkStressDeleteRepost_Mongo(b *testing.B) {
	runStressDeleteRepost(b, test.StressModeMongo)
}
func BenchmarkStressDeleteRepost_Postgres(b *testing.B) {
	runStressDeleteRepost(b, test.StressModePostgres)
}

func BenchmarkStressGetUserReposts_Redis(b *testing.B) {
	runStressGetUserReposts(b, test.StressModeRedis)
}
func BenchmarkStressGetUserReposts_Mongo(b *testing.B) {
	runStressGetUserReposts(b, test.StressModeMongo)
}
func BenchmarkStressGetUserReposts_Postgres(b *testing.B) {
	runStressGetUserReposts(b, test.StressModePostgres)
}
