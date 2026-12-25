package comment_handlers_benchmark_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/comment_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/comment_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

const stressCommentPageLimit = 50

func newCommentStressRouter(uid int64) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	auth := func(c *gin.Context) {
		c.Set("userID", uid)
		c.Next()
	}
	r.POST("/comment/set", auth, comment_handlers.CreateCommentHandler)
	r.DELETE("/comment/delete", auth, comment_handlers.DeleteCommentHandler)
	r.POST("/comment/get", auth, comment_handlers.GetCommentsHandler)
	r.PUT("/comment/update", auth, comment_handlers.UpdateCommentHandler)
	return r
}

func stressCommentBenchmarks() []test.StressBenchEntry {
	pageVol := fmt.Sprintf("%d/200 comments", stressCommentPageLimit)
	poolVol := "200 comments"
	return []test.StressBenchEntry{
		{Name: "BenchmarkStressCreateComment_Redis", Route: "POST /comment/set", Mode: test.StressModeRedis, Volume: poolVol, Fn: BenchmarkStressCreateComment_Redis},
		{Name: "BenchmarkStressCreateComment_Mongo", Route: "POST /comment/set", Mode: test.StressModeMongo, Volume: poolVol, Fn: BenchmarkStressCreateComment_Mongo},
		{Name: "BenchmarkStressCreateComment_Postgres", Route: "POST /comment/set", Mode: test.StressModePostgres, Volume: poolVol, Fn: BenchmarkStressCreateComment_Postgres},

		{Name: "BenchmarkStressDeleteComment_Redis", Route: "DELETE /comment/delete", Mode: test.StressModeRedis, Volume: poolVol, Fn: BenchmarkStressDeleteComment_Redis},
		{Name: "BenchmarkStressDeleteComment_Mongo", Route: "DELETE /comment/delete", Mode: test.StressModeMongo, Volume: poolVol, Fn: BenchmarkStressDeleteComment_Mongo},
		{Name: "BenchmarkStressDeleteComment_Postgres", Route: "DELETE /comment/delete", Mode: test.StressModePostgres, Volume: poolVol, Fn: BenchmarkStressDeleteComment_Postgres},

		{Name: "BenchmarkStressGetComments_Redis", Route: "POST /comment/get", Mode: test.StressModeRedis, Volume: pageVol, Fn: BenchmarkStressGetComments_Redis},
		{Name: "BenchmarkStressGetComments_Mongo", Route: "POST /comment/get", Mode: test.StressModeMongo, Volume: pageVol, Fn: BenchmarkStressGetComments_Mongo},
		{Name: "BenchmarkStressGetComments_Postgres", Route: "POST /comment/get", Mode: test.StressModePostgres, Volume: pageVol, Fn: BenchmarkStressGetComments_Postgres},

		{Name: "BenchmarkStressUpdateComment_Redis", Route: "PUT /comment/update", Mode: test.StressModeRedis, Volume: poolVol, Fn: BenchmarkStressUpdateComment_Redis},
		{Name: "BenchmarkStressUpdateComment_Mongo", Route: "PUT /comment/update", Mode: test.StressModeMongo, Volume: poolVol, Fn: BenchmarkStressUpdateComment_Mongo},
		{Name: "BenchmarkStressUpdateComment_Postgres", Route: "PUT /comment/update", Mode: test.StressModePostgres, Volume: poolVol, Fn: BenchmarkStressUpdateComment_Postgres},
	}
}

func runStressCreateComment(b *testing.B, mode string) {
	env := test.SetupRealBenchEnvTB(b)
	require.NoError(b, pkg.InitSnowflake(1))
	ctx := context.Background()
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	env.SeedRealDataset(b, ctx, ds)

	switch mode {
	case test.StressModeRedis:
		for _, c := range ds.HotComments {
			require.NoError(b, object_cache_service.SetCommentInObjectCache(ctx, c))
			require.NoError(b, redis.PostComments.ZAdd(ctx, ds.HotPostID, float64(c.Score), strconv.FormatInt(c.ID, 10)))
		}
	case test.StressModePostgres:
		require.NoError(b, env.CleanMongo(ctx))
	}

	r := newCommentStressRouter(ds.PrimaryUserID)
	payload, _ := json.Marshal(comment_models.CreateCommentInput{
		PostID:  ds.HotPostID,
		Content: "Super commentaire de stress sur le post phare !",
	})
	restorePrereqs := func() { ds.SeedUsersL1(b, ctx, 1) }

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		test.ResetL1ForFallback(b, mode, restorePrereqs)
		req := httptest.NewRequest(http.MethodPost, "/comment/set", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("[%s] expected 200, got %d: %s", mode, w.Code, w.Body.String())
		}
	}
}

func runStressDeleteComment(b *testing.B, mode string) {
	env := test.SetupRealBenchEnvTB(b)
	ctx := context.Background()
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	ds.HotComments[0].UserID = ds.PrimaryUserID
	target := ds.HotComments[0]
	env.SeedRealDataset(b, ctx, ds)

	switch mode {
	case test.StressModeRedis:
		for _, c := range ds.HotComments {
			require.NoError(b, object_cache_service.SetCommentInObjectCache(ctx, c))
			require.NoError(b, redis.PostComments.ZAdd(ctx, ds.HotPostID, float64(c.Score), strconv.FormatInt(c.ID, 10)))
		}
	case test.StressModePostgres:
		require.NoError(b, env.CleanMongo(ctx))
	}

	r := newCommentStressRouter(ds.PrimaryUserID)
	payload, _ := json.Marshal(comment_models.DeleteCommentInput{CommentID: target.ID})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if mode == test.StressModeRedis {
			b.StopTimer()
			require.NoError(b, object_cache_service.SetCommentInObjectCache(ctx, target))
			require.NoError(b, redis.PostComments.ZAdd(ctx, ds.HotPostID, float64(target.Score), strconv.FormatInt(target.ID, 10)))
			b.StartTimer()
		} else {
			test.ResetL1ForFallback(b, mode, nil)
		}
		req := httptest.NewRequest(http.MethodDelete, "/comment/delete", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("[%s] expected 200, got %d: %s", mode, w.Code, w.Body.String())
		}
	}
}

func runStressGetComments(b *testing.B, mode string) {
	env := test.SetupRealBenchEnvTB(b)
	ctx := context.Background()
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	env.SeedRealDataset(b, ctx, ds)

	switch mode {
	case test.StressModeRedis:
		for _, c := range ds.HotComments {
			require.NoError(b, object_cache_service.SetCommentInObjectCache(ctx, c))
			require.NoError(b, redis.PostComments.ZAdd(ctx, ds.HotPostID, float64(c.Score), strconv.FormatInt(c.ID, 10)))
		}
	case test.StressModePostgres:
		require.NoError(b, env.CleanMongo(ctx))
	}

	r := newCommentStressRouter(ds.PrimaryUserID)
	payload, _ := json.Marshal(comment_models.GetCommentsInput{
		PostID: ds.HotPostID,
		Limit:  stressCommentPageLimit,
		Offset: 0,
	})
	restorePrereqs := func() { ds.SeedUsersL1(b, ctx, 250) }

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		test.ResetL1ForFallback(b, mode, restorePrereqs)
		req := httptest.NewRequest(http.MethodPost, "/comment/get", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("[%s] expected 200, got %d: %s", mode, w.Code, w.Body.String())
		}
	}
}

func runStressUpdateComment(b *testing.B, mode string) {
	env := test.SetupRealBenchEnvTB(b)
	ctx := context.Background()
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	ds.HotComments[0].UserID = ds.PrimaryUserID
	target := ds.HotComments[0]
	env.SeedRealDataset(b, ctx, ds)

	switch mode {
	case test.StressModeRedis:
		for _, c := range ds.HotComments {
			require.NoError(b, object_cache_service.SetCommentInObjectCache(ctx, c))
		}
	case test.StressModePostgres:
		require.NoError(b, env.CleanMongo(ctx))
	}

	r := newCommentStressRouter(ds.PrimaryUserID)
	payload, _ := json.Marshal(comment_models.UpdateCommentInput{
		CommentID: target.ID,
		Content:   "Commentaire mis à jour sous charge stress",
	})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		test.ResetL1ForFallback(b, mode, nil)
		req := httptest.NewRequest(http.MethodPut, "/comment/update", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("[%s] expected 200, got %d: %s", mode, w.Code, w.Body.String())
		}
	}
}

func BenchmarkStressCreateComment_Redis(b *testing.B) {
	runStressCreateComment(b, test.StressModeRedis)
}
func BenchmarkStressCreateComment_Mongo(b *testing.B) {
	runStressCreateComment(b, test.StressModeMongo)
}
func BenchmarkStressCreateComment_Postgres(b *testing.B) {
	runStressCreateComment(b, test.StressModePostgres)
}
func BenchmarkStressDeleteComment_Redis(b *testing.B) {
	runStressDeleteComment(b, test.StressModeRedis)
}
func BenchmarkStressDeleteComment_Mongo(b *testing.B) {
	runStressDeleteComment(b, test.StressModeMongo)
}
func BenchmarkStressDeleteComment_Postgres(b *testing.B) {
	runStressDeleteComment(b, test.StressModePostgres)
}
func BenchmarkStressGetComments_Redis(b *testing.B) { runStressGetComments(b, test.StressModeRedis) }
func BenchmarkStressGetComments_Mongo(b *testing.B) { runStressGetComments(b, test.StressModeMongo) }
func BenchmarkStressGetComments_Postgres(b *testing.B) {
	runStressGetComments(b, test.StressModePostgres)
}
func BenchmarkStressUpdateComment_Redis(b *testing.B) {
	runStressUpdateComment(b, test.StressModeRedis)
}
func BenchmarkStressUpdateComment_Mongo(b *testing.B) {
	runStressUpdateComment(b, test.StressModeMongo)
}
func BenchmarkStressUpdateComment_Postgres(b *testing.B) {
	runStressUpdateComment(b, test.StressModePostgres)
}
