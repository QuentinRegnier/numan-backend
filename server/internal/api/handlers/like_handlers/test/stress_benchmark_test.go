package like_handlers_benchmark_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/like_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/like_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

const stressLikePageLimit = 50

func newLikeStressRouter(uid int64) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	auth := func(c *gin.Context) {
		c.Set("userID", uid)
		c.Next()
	}
	r.POST("/like/post/get", auth, like_handlers.GetPostLikesHandler)
	r.POST("/like/comment/set", auth, like_handlers.LikeCommentHandler)
	r.POST("/like/post/set", auth, like_handlers.LikePostHandler)
	return r
}

func stressLikeBenchmarks() []test.StressBenchEntry {
	pageVol := fmt.Sprintf("%d/200 likes", stressLikePageLimit)
	poolVol := "200 likes"
	return []test.StressBenchEntry{
		{Name: "BenchmarkStressGetPostLikes_Redis", Route: "POST /like/post/get", Mode: test.StressModeRedis, Volume: pageVol, Fn: BenchmarkStressGetPostLikes_Redis},
		{Name: "BenchmarkStressGetPostLikes_Mongo", Route: "POST /like/post/get", Mode: test.StressModeMongo, Volume: pageVol, Fn: BenchmarkStressGetPostLikes_Mongo},
		{Name: "BenchmarkStressGetPostLikes_Postgres", Route: "POST /like/post/get", Mode: test.StressModePostgres, Volume: pageVol, Fn: BenchmarkStressGetPostLikes_Postgres},

		{Name: "BenchmarkStressLikeComment_Redis", Route: "POST /like/comment/set", Mode: test.StressModeRedis, Volume: poolVol, Fn: BenchmarkStressLikeComment_Redis},
		{Name: "BenchmarkStressLikeComment_Mongo", Route: "POST /like/comment/set", Mode: test.StressModeMongo, Volume: poolVol, Fn: BenchmarkStressLikeComment_Mongo},
		{Name: "BenchmarkStressLikeComment_Postgres", Route: "POST /like/comment/set", Mode: test.StressModePostgres, Volume: poolVol, Fn: BenchmarkStressLikeComment_Postgres},

		{Name: "BenchmarkStressLikePost_Redis", Route: "POST /like/post/set", Mode: test.StressModeRedis, Volume: poolVol, Fn: BenchmarkStressLikePost_Redis},
		{Name: "BenchmarkStressLikePost_Mongo", Route: "POST /like/post/set", Mode: test.StressModeMongo, Volume: poolVol, Fn: BenchmarkStressLikePost_Mongo},
		{Name: "BenchmarkStressLikePost_Postgres", Route: "POST /like/post/set", Mode: test.StressModePostgres, Volume: poolVol, Fn: BenchmarkStressLikePost_Postgres},
	}
}

func runStressGetPostLikes(b *testing.B, mode string) {
	env := test.SetupRealBenchEnvTB(b)
	ctx := context.Background()
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	env.SeedRealDataset(b, ctx, ds)
	if mode == test.StressModePostgres {
		require.NoError(b, env.CleanMongo(ctx))
	}

	r := newLikeStressRouter(ds.PrimaryUserID)
	payload, _ := json.Marshal(like_models.GetPostLikesInput{
		PostID: ds.HotPostID,
		Limit:  stressLikePageLimit,
		Offset: 0,
	})
	restorePrereqs := func() { ds.SeedUsersL1(b, ctx, 250) }

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		test.ResetL1ForFallback(b, mode, restorePrereqs)
		req := httptest.NewRequest(http.MethodPost, "/like/post/get", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("[%s] expected 200, got %d: %s", mode, w.Code, w.Body.String())
		}
	}
}

func runStressLikeComment(b *testing.B, mode string) {
	env := test.SetupRealBenchEnvTB(b)
	require.NoError(b, pkg.InitSnowflake(1))
	ctx := context.Background()
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	env.SeedRealDataset(b, ctx, ds)
	targetComment := ds.HotComments[0]

	switch mode {
	case test.StressModeRedis:
		for _, c := range ds.HotComments {
			require.NoError(b, object_cache_service.SetCommentInObjectCache(ctx, c))
		}
	case test.StressModePostgres:
		require.NoError(b, env.CleanMongo(ctx))
	}

	r := newLikeStressRouter(ds.PrimaryUserID)
	payloadLike, _ := json.Marshal(like_models.LikeCommentInput{CommentID: targetComment.ID, Action: "like"})
	payloadUnlike, _ := json.Marshal(like_models.LikeCommentInput{CommentID: targetComment.ID, Action: "unlike"})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		test.ResetL1ForFallback(b, mode, nil)
		p := payloadLike
		if mode == test.StressModeRedis && i%2 == 1 {
			p = payloadUnlike
		}
		req := httptest.NewRequest(http.MethodPost, "/like/comment/set", bytes.NewReader(p))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("[%s] expected 200, got %d: %s", mode, w.Code, w.Body.String())
		}
	}
}

func runStressLikePost(b *testing.B, mode string) {
	env := test.SetupRealBenchEnvTB(b)
	require.NoError(b, pkg.InitSnowflake(1))
	ctx := context.Background()
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	env.SeedRealDataset(b, ctx, ds)
	if mode == test.StressModePostgres {
		require.NoError(b, env.CleanMongo(ctx))
	}

	r := newLikeStressRouter(ds.PrimaryUserID)
	payloadLike, _ := json.Marshal(like_models.LikePostInput{PostID: ds.HotPostID, Action: "like"})
	payloadUnlike, _ := json.Marshal(like_models.LikePostInput{PostID: ds.HotPostID, Action: "unlike"})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		test.ResetL1ForFallback(b, mode, nil)
		p := payloadLike
		if mode == test.StressModeRedis && i%2 == 1 {
			p = payloadUnlike
		}
		req := httptest.NewRequest(http.MethodPost, "/like/post/set", bytes.NewReader(p))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("[%s] expected 200, got %d: %s", mode, w.Code, w.Body.String())
		}
	}
}

func BenchmarkStressGetPostLikes_Redis(b *testing.B) { runStressGetPostLikes(b, test.StressModeRedis) }
func BenchmarkStressGetPostLikes_Mongo(b *testing.B) { runStressGetPostLikes(b, test.StressModeMongo) }
func BenchmarkStressGetPostLikes_Postgres(b *testing.B) {
	runStressGetPostLikes(b, test.StressModePostgres)
}
func BenchmarkStressLikeComment_Redis(b *testing.B) { runStressLikeComment(b, test.StressModeRedis) }
func BenchmarkStressLikeComment_Mongo(b *testing.B) { runStressLikeComment(b, test.StressModeMongo) }
func BenchmarkStressLikeComment_Postgres(b *testing.B) {
	runStressLikeComment(b, test.StressModePostgres)
}
func BenchmarkStressLikePost_Redis(b *testing.B)    { runStressLikePost(b, test.StressModeRedis) }
func BenchmarkStressLikePost_Mongo(b *testing.B)    { runStressLikePost(b, test.StressModeMongo) }
func BenchmarkStressLikePost_Postgres(b *testing.B) { runStressLikePost(b, test.StressModePostgres) }
