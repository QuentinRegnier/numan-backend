package post_handlers_benchmark_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/post_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/media_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/post_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

const (
	stressPostBatchSize  = 50
	stressPostPoolSize   = 200
	stressUserPostsLimit = 20
	stressUserPostsPool  = 120
)

func newPostStressRouter(uid int64) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	auth := func(c *gin.Context) {
		c.Set("userID", uid)
		c.Next()
	}
	r.POST("/posts/set", auth, post_handlers.CreatePostHandler)
	r.DELETE("/posts/delete", auth, post_handlers.DeletePostHandler)
	r.POST("/posts/get", auth, post_handlers.GetPostHandler)
	r.POST("/posts/user/get", auth, post_handlers.GetUserPostsHandler)
	r.PUT("/posts/update", auth, post_handlers.UpdatePostHandler)
	return r
}

func stressPostBenchmarks() []test.StressBenchEntry {
	batchVol := fmt.Sprintf("%d/%d posts", stressPostBatchSize, stressPostPoolSize)
	userPostsVol := fmt.Sprintf("%d/%d posts", stressUserPostsLimit, stressUserPostsPool)
	mutVol := fmt.Sprintf("%d pool", stressPostPoolSize)
	return []test.StressBenchEntry{
		{Name: "BenchmarkStressCreatePost_Redis", Route: "POST /posts/set", Mode: test.StressModeRedis, Volume: mutVol, Fn: BenchmarkStressCreatePost_Redis},
		{Name: "BenchmarkStressCreatePost_Mongo", Route: "POST /posts/set", Mode: test.StressModeMongo, Volume: mutVol, Fn: BenchmarkStressCreatePost_Mongo},
		{Name: "BenchmarkStressCreatePost_Postgres", Route: "POST /posts/set", Mode: test.StressModePostgres, Volume: mutVol, Fn: BenchmarkStressCreatePost_Postgres},

		{Name: "BenchmarkStressDeletePost_Redis", Route: "DELETE /posts/delete", Mode: test.StressModeRedis, Volume: mutVol, Fn: BenchmarkStressDeletePost_Redis},
		{Name: "BenchmarkStressDeletePost_Mongo", Route: "DELETE /posts/delete", Mode: test.StressModeMongo, Volume: mutVol, Fn: BenchmarkStressDeletePost_Mongo},
		{Name: "BenchmarkStressDeletePost_Postgres", Route: "DELETE /posts/delete", Mode: test.StressModePostgres, Volume: mutVol, Fn: BenchmarkStressDeletePost_Postgres},

		{Name: "BenchmarkStressGetPost_Redis", Route: "POST /posts/get", Mode: test.StressModeRedis, Volume: batchVol, Fn: BenchmarkStressGetPost_Redis},
		{Name: "BenchmarkStressGetPost_Mongo", Route: "POST /posts/get", Mode: test.StressModeMongo, Volume: batchVol, Fn: BenchmarkStressGetPost_Mongo},
		{Name: "BenchmarkStressGetPost_Postgres", Route: "POST /posts/get", Mode: test.StressModePostgres, Volume: batchVol, Fn: BenchmarkStressGetPost_Postgres},

		{Name: "BenchmarkStressGetUserPosts_Redis", Route: "POST /posts/user/get", Mode: test.StressModeRedis, Volume: userPostsVol, Fn: BenchmarkStressGetUserPosts_Redis},
		{Name: "BenchmarkStressGetUserPosts_Mongo", Route: "POST /posts/user/get", Mode: test.StressModeMongo, Volume: userPostsVol, Fn: BenchmarkStressGetUserPosts_Mongo},
		{Name: "BenchmarkStressGetUserPosts_Postgres", Route: "POST /posts/user/get", Mode: test.StressModePostgres, Volume: userPostsVol, Fn: BenchmarkStressGetUserPosts_Postgres},

		{Name: "BenchmarkStressUpdatePost_Redis", Route: "PUT /posts/update", Mode: test.StressModeRedis, Volume: mutVol, Fn: BenchmarkStressUpdatePost_Redis},
		{Name: "BenchmarkStressUpdatePost_Mongo", Route: "PUT /posts/update", Mode: test.StressModeMongo, Volume: mutVol, Fn: BenchmarkStressUpdatePost_Mongo},
		{Name: "BenchmarkStressUpdatePost_Postgres", Route: "PUT /posts/update", Mode: test.StressModePostgres, Volume: mutVol, Fn: BenchmarkStressUpdatePost_Postgres},
	}
}

func buildUserPosts(ds *test.StressDataset, count int) []post_models.PostPayload {
	posts := make([]post_models.PostPayload, count)
	for i := 0; i < count; i++ {
		p := ds.Posts[i]
		p.UserID = ds.PrimaryUserID
		p.CommentCount = 0
		posts[i] = p
	}
	return posts
}

func runStressCreatePost(b *testing.B, mode string) {
	env := test.SetupRealBenchEnvTB(b)
	require.NoError(b, pkg.InitSnowflake(1))
	ctx := context.Background()
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	env.SeedRealDataset(b, ctx, ds)

	mediaID := int64(500000)
	pendingMedia := media_models.MediaPayload{
		ID:          mediaID,
		OwnerID:     ds.PrimaryUserID,
		StoragePath: "posts/500000.avif",
		Visibility:  variables.MediaVisibilityPending,
		CreatedAt:   ds.NowMs,
		UpdatedAt:   ds.NowMs,
	}

	if mode == test.StressModePostgres {
		require.NoError(b, env.CleanMongo(ctx))
	}

	r := newPostStressRouter(ds.PrimaryUserID)
	payload, _ := json.Marshal(post_models.CreatePostInput{
		Content:    "Post stress benchmark #golang #perf",
		Hashtags:   []string{"golang", "perf"},
		MediaIDs:   []int64{mediaID},
		Visibility: variables.PostVisibilityAll,
		LangISO:    "fr",
	})

	restorePrereqs := func() {
		ds.SeedUsersL1(b, ctx, 1)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if mode == test.StressModeRedis {
			b.StopTimer()
			require.NoError(b, object_cache_service.SetMediaInObjectCache(ctx, pendingMedia))
			b.StartTimer()
		} else {
			test.ResetL1ForFallback(b, mode, restorePrereqs)
		}

		req := httptest.NewRequest(http.MethodPost, "/posts/set", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code < 200 || w.Code >= 300 {
			b.Fatalf("[%s] expected 2xx, got %d: %s", mode, w.Code, w.Body.String())
		}
	}
}

func runStressDeletePost(b *testing.B, mode string) {
	env := test.SetupRealBenchEnvTB(b)
	ctx := context.Background()
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	env.SeedRealDataset(b, ctx, ds)
	target := ds.Posts[0]
	target.UserID = ds.PrimaryUserID
	target.CommentCount = 0

	if mode == test.StressModePostgres {
		require.NoError(b, env.CleanMongo(ctx))
	}

	r := newPostStressRouter(ds.PrimaryUserID)
	payload, _ := json.Marshal(post_models.DeletePostInput{PostID: target.ID})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if mode == test.StressModeRedis {
			b.StopTimer()
			require.NoError(b, object_cache_service.SetPostInObjectCache(ctx, target))
			b.StartTimer()
		} else {
			test.ResetL1ForFallback(b, mode, nil)
		}

		req := httptest.NewRequest(http.MethodDelete, "/posts/delete", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("[%s] expected 200, got %d: %s", mode, w.Code, w.Body.String())
		}
	}
}

func runStressGetPost(b *testing.B, mode string) {
	env := test.SetupRealBenchEnvTB(b)
	ctx := context.Background()
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	env.SeedRealDataset(b, ctx, ds)

	posts := make([]post_models.PostPayload, stressPostPoolSize)
	for i := 0; i < stressPostPoolSize; i++ {
		p := ds.Posts[i]
		p.CommentCount = 0
		posts[i] = p
	}
	ids := make([]int64, stressPostBatchSize)
	for i := 0; i < stressPostBatchSize; i++ {
		ids[i] = posts[i].ID
	}

	restorePrereqs := func() {
		ds.SeedUsersL1(b, ctx, stressPostPoolSize)
		_ = redis.UserRepostsIndex.ZAdd(ctx, ds.PrimaryUserID, 0, variables.UserRepostsEmptyMarker)
	}

	switch mode {
	case test.StressModeRedis:
		restorePrereqs()
		for _, p := range posts {
			require.NoError(b, object_cache_service.SetPostInObjectCache(ctx, p))
		}
	case test.StressModePostgres:
		require.NoError(b, env.CleanMongo(ctx))
	}

	r := newPostStressRouter(ds.PrimaryUserID)
	payload, _ := json.Marshal(post_models.GetPostInput{PostIDs: ids})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		test.ResetL1ForFallback(b, mode, restorePrereqs)

		req := httptest.NewRequest(http.MethodPost, "/posts/get", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("[%s] expected 200, got %d: %s", mode, w.Code, w.Body.String())
		}
	}
}

func runStressGetUserPosts(b *testing.B, mode string) {
	env := test.SetupRealBenchEnvTB(b)
	ctx := context.Background()
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	env.SeedRealDataset(b, ctx, ds)
	userPosts := buildUserPosts(ds, stressUserPostsPool)

	restorePrereqs := func() {
		ds.SeedUsersL1(b, ctx, 1)
		_ = redis.UserRepostsIndex.ZAdd(ctx, ds.PrimaryUserID, 0, variables.UserRepostsEmptyMarker)
		if mode == test.StressModeMongo {
			for _, p := range userPosts {
				_ = redis.UserTimeline.ZAdd(ctx, ds.PrimaryUserID, float64(p.CreatedAt), strconv.FormatInt(p.ID, 10))
			}
		}
	}

	switch mode {
	case test.StressModeRedis:
		restorePrereqs()
		for _, p := range userPosts {
			require.NoError(b, object_cache_service.SetPostInObjectCache(ctx, p))
			require.NoError(b, redis.UserTimeline.ZAdd(ctx, ds.PrimaryUserID, float64(p.CreatedAt), strconv.FormatInt(p.ID, 10)))
		}
	case test.StressModePostgres:
		require.NoError(b, env.CleanMongo(ctx))
	}

	r := newPostStressRouter(ds.PrimaryUserID)
	payload, _ := json.Marshal(post_models.GetUserPostsInput{
		TargetUserID: ds.PrimaryUserID,
		Limit:        stressUserPostsLimit,
		Offset:       0,
	})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		test.ResetL1ForFallback(b, mode, restorePrereqs)

		req := httptest.NewRequest(http.MethodPost, "/posts/user/get", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("[%s] expected 200, got %d: %s", mode, w.Code, w.Body.String())
		}
	}
}

func runStressUpdatePost(b *testing.B, mode string) {
	env := test.SetupRealBenchEnvTB(b)
	ctx := context.Background()
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	env.SeedRealDataset(b, ctx, ds)
	target := ds.Posts[0]
	target.UserID = ds.PrimaryUserID

	if mode == test.StressModePostgres {
		require.NoError(b, env.CleanMongo(ctx))
	}

	r := newPostStressRouter(ds.PrimaryUserID)
	payload, _ := json.Marshal(post_models.UpdatePostInput{
		PostID:     target.ID,
		Content:    "Post mis à jour sous charge stress #golang",
		Visibility: variables.PostVisibilityAll,
	})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		test.ResetL1ForFallback(b, mode, nil)

		req := httptest.NewRequest(http.MethodPut, "/posts/update", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("[%s] expected 200, got %d: %s", mode, w.Code, w.Body.String())
		}
	}
}

func BenchmarkStressCreatePost_Redis(b *testing.B) { runStressCreatePost(b, test.StressModeRedis) }
func BenchmarkStressCreatePost_Mongo(b *testing.B) { runStressCreatePost(b, test.StressModeMongo) }
func BenchmarkStressCreatePost_Postgres(b *testing.B) {
	runStressCreatePost(b, test.StressModePostgres)
}

func BenchmarkStressDeletePost_Redis(b *testing.B) { runStressDeletePost(b, test.StressModeRedis) }
func BenchmarkStressDeletePost_Mongo(b *testing.B) { runStressDeletePost(b, test.StressModeMongo) }
func BenchmarkStressDeletePost_Postgres(b *testing.B) {
	runStressDeletePost(b, test.StressModePostgres)
}

func BenchmarkStressGetPost_Redis(b *testing.B)    { runStressGetPost(b, test.StressModeRedis) }
func BenchmarkStressGetPost_Mongo(b *testing.B)    { runStressGetPost(b, test.StressModeMongo) }
func BenchmarkStressGetPost_Postgres(b *testing.B) { runStressGetPost(b, test.StressModePostgres) }

func BenchmarkStressGetUserPosts_Redis(b *testing.B) { runStressGetUserPosts(b, test.StressModeRedis) }
func BenchmarkStressGetUserPosts_Mongo(b *testing.B) { runStressGetUserPosts(b, test.StressModeMongo) }
func BenchmarkStressGetUserPosts_Postgres(b *testing.B) {
	runStressGetUserPosts(b, test.StressModePostgres)
}

func BenchmarkStressUpdatePost_Redis(b *testing.B) { runStressUpdatePost(b, test.StressModeRedis) }
func BenchmarkStressUpdatePost_Mongo(b *testing.B) { runStressUpdatePost(b, test.StressModeMongo) }
func BenchmarkStressUpdatePost_Postgres(b *testing.B) {
	runStressUpdatePost(b, test.StressModePostgres)
}
