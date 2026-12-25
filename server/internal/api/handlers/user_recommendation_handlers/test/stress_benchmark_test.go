package user_recommendation_handlers_benchmark_test

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/user_recommendation_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/user_recommendation_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

const stressUserRecoCandidates = 100

func stressUserRecommendationBenchmarks() []test.StressBenchEntry {
	return []test.StressBenchEntry{
		{Name: "BenchmarkStressGetUserRecommendations_Redis", Route: "POST /users/recommendations", Mode: test.StressModeRedis, Volume: "100 cands", Fn: BenchmarkStressGetUserRecommendations_Redis},
		{Name: "BenchmarkStressGetUserRecommendations_Mongo", Route: "POST /users/recommendations", Mode: test.StressModeMongo, Volume: "100 cands", Fn: BenchmarkStressGetUserRecommendations_Mongo},
		{Name: "BenchmarkStressGetUserRecommendations_Postgres", Route: "POST /users/recommendations", Mode: test.StressModePostgres, Volume: "100 cands", Fn: BenchmarkStressGetUserRecommendations_Postgres},

		{Name: "BenchmarkStressForceUserRecommendations_Redis", Route: "POST /users/recommendations/force", Mode: test.StressModeRedis, Volume: "100 cands", Fn: BenchmarkStressForceUserRecommendations_Redis},
		{Name: "BenchmarkStressForceUserRecommendations_Mongo", Route: "POST /users/recommendations/force", Mode: test.StressModeMongo, Volume: "100 cands", Fn: BenchmarkStressForceUserRecommendations_Mongo},
		{Name: "BenchmarkStressForceUserRecommendations_Postgres", Route: "POST /users/recommendations/force", Mode: test.StressModePostgres, Volume: "100 cands", Fn: BenchmarkStressForceUserRecommendations_Postgres},

		{Name: "BenchmarkStressSkipUserRecommendation_Redis", Route: "POST /users/recommendations/skips", Mode: test.StressModeRedis, Volume: "500 users", Fn: BenchmarkStressSkipUserRecommendation_Redis},
		{Name: "BenchmarkStressSkipUserRecommendation_Mongo", Route: "POST /users/recommendations/skips", Mode: test.StressModeMongo, Volume: "500 users", Fn: BenchmarkStressSkipUserRecommendation_Mongo},
		{Name: "BenchmarkStressSkipUserRecommendation_Postgres", Route: "POST /users/recommendations/skips", Mode: test.StressModePostgres, Volume: "500 users", Fn: BenchmarkStressSkipUserRecommendation_Postgres},
	}
}

func BenchmarkStressGetUserRecommendations_Redis(b *testing.B) {
	runStressUserRecommendations(b, test.StressModeRedis, false)
}

func BenchmarkStressGetUserRecommendations_Mongo(b *testing.B) {
	runStressUserRecommendations(b, test.StressModeMongo, false)
}

func BenchmarkStressGetUserRecommendations_Postgres(b *testing.B) {
	runStressUserRecommendations(b, test.StressModePostgres, false)
}

func BenchmarkStressForceUserRecommendations_Redis(b *testing.B) {
	runStressUserRecommendations(b, test.StressModeRedis, true)
}

func BenchmarkStressForceUserRecommendations_Mongo(b *testing.B) {
	runStressUserRecommendations(b, test.StressModeMongo, true)
}

func BenchmarkStressForceUserRecommendations_Postgres(b *testing.B) {
	runStressUserRecommendations(b, test.StressModePostgres, true)
}

func BenchmarkStressSkipUserRecommendation_Redis(b *testing.B) {
	runStressSkipUserRecommendation(b, test.StressModeRedis)
}

func BenchmarkStressSkipUserRecommendation_Mongo(b *testing.B) {
	runStressSkipUserRecommendation(b, test.StressModeMongo)
}

func BenchmarkStressSkipUserRecommendation_Postgres(b *testing.B) {
	runStressSkipUserRecommendation(b, test.StressModePostgres)
}

func runStressUserRecommendations(b *testing.B, mode string, force bool) {
	b.Helper()
	gin.SetMode(gin.TestMode)
	env := test.SetupRealBenchEnvTB(b)
	ctx := context.Background()
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	env.SeedRealDataset(b, ctx, ds)

	numCandidates := min(stressUserRecoCandidates, len(ds.Users)-1)

	switch mode {
	case test.StressModeRedis:
		for i := 0; i <= numCandidates; i++ {
			u := ds.Users[i]
			seedRecoBenchUser(b, ctx, u.Lite.ID, u.Lite.Username)
		}
		if err := user_recommendation_service.GenerateUserRecommendations(ctx, ds.PrimaryUserID); err != nil {
			b.Fatalf("generate recommendations: %v", err)
		}

	case test.StressModeMongo:
		origWait := variables.UserRecoSyncWaitTimeout
		variables.UserRecoSyncWaitTimeout = 0
		b.Cleanup(func() { variables.UserRecoSyncWaitTimeout = origWait })

	case test.StressModePostgres:
		origWait := variables.UserRecoSyncWaitTimeout
		variables.UserRecoSyncWaitTimeout = 0
		b.Cleanup(func() { variables.UserRecoSyncWaitTimeout = origWait })
		require.NoError(b, env.CleanMongo(ctx))
	}

	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("trace_id", "bench-stress-user-reco")
		c.Set("userID", ds.PrimaryUserID)
		c.Next()
	})
	path := "/users/recommendations"
	body := []byte(`{"sort":"global","limit":20}`)
	if force {
		path = "/users/recommendations/force"
		r.POST(path, user_recommendation_handlers.ForceUserRecommendationsHandler)
		body = []byte(`{"sort":"geo","limit":20}`)
	} else {
		r.POST(path, user_recommendation_handlers.GetUserRecommendationsHandler)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		test.ResetL1ForFallback(b, mode, nil)
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("[%s] expected 200, got %d: %s", mode, w.Code, w.Body.String())
		}
	}
}

func runStressSkipUserRecommendation(b *testing.B, mode string) {
	b.Helper()
	gin.SetMode(gin.TestMode)
	_ = pkg.InitSnowflake(1)
	env := test.SetupRealBenchEnvTB(b)
	ctx := context.Background()
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	env.SeedRealDataset(b, ctx, ds)

	if mode == test.StressModePostgres {
		require.NoError(b, env.CleanMongo(ctx))
	}

	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("trace_id", "bench-stress-user-reco-skip")
		c.Set("userID", ds.PrimaryUserID)
		c.Next()
	})
	r.POST("/users/recommendations/skips", user_recommendation_handlers.SkipUserRecommendationHandler)

	body := []byte(fmt.Sprintf(`{"skipped_user_id":%d}`, ds.Users[1].Lite.ID))

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		test.ResetL1ForFallback(b, mode, nil)
		req := httptest.NewRequest(http.MethodPost, "/users/recommendations/skips", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("[%s] expected 200, got %d: %s", mode, w.Code, w.Body.String())
		}
	}
}
