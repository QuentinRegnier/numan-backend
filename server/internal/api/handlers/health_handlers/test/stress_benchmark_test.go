package health_handlers_benchmark_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/health_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/health_service"
	"github.com/gin-gonic/gin"
)

func runStressLiveness(b *testing.B, mode string) {
	b.Helper()
	gin.SetMode(gin.TestMode)
	health_service.SetNodeIdentity("dc-eu-1", "api_node", 1)
	b.Cleanup(func() {
		health_service.SetNodeIdentity("", "", 0)
		health_service.SetShuttingDown(false)
	})

	env := test.SetupRealBenchEnvTB(b)
	ctx := context.Background()
	_ = env.FlushRedis(ctx)
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	if mode == test.StressModeRedis {
		ds.SeedUsersL1(b, ctx, 100)
	}

	r := gin.New()
	r.GET("/healthz", health_handlers.LivenessHandler)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		test.ResetL1ForFallback(b, mode, nil)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/healthz", nil))
		if w.Code != http.StatusOK {
			b.Fatalf("expected 200 in mode %s, got %d: %s", mode, w.Code, w.Body.String())
		}
	}
}

func runStressReadiness(b *testing.B, mode string) {
	b.Helper()
	gin.SetMode(gin.TestMode)
	health_service.SetNodeIdentity("dc-eu-1", "api_node", 1)
	b.Cleanup(func() {
		health_service.SetNodeIdentity("", "", 0)
		health_service.SetShuttingDown(false)
	})

	env := test.SetupRealBenchEnvTB(b)
	ctx := context.Background()
	_ = env.FlushRedis(ctx)
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	if mode == test.StressModeRedis {
		ds.SeedUsersL1(b, ctx, 100)
	}

	checker := health_service.ReadinessChecker{
		CheckRedis: func(c context.Context) error {
			return env.Redis.Ping(c).Err()
		},
		CheckRedisObjects: func(c context.Context) error {
			return env.Redis.Ping(c).Err()
		},
		CheckPostgres: func(c context.Context) error {
			return env.Postgres.PingContext(c)
		},
		CheckMongo: func(c context.Context) error {
			return env.Mongo.Ping(c, nil)
		},
	}

	r := gin.New()
	r.GET("/readyz", health_handlers.NewReadinessHandler(checker))

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		test.ResetL1ForFallback(b, mode, nil)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/readyz", nil))
		if w.Code != http.StatusOK {
			b.Fatalf("expected 200 in mode %s, got %d: %s", mode, w.Code, w.Body.String())
		}
	}
}

func BenchmarkStressLiveness_Redis(b *testing.B)    { runStressLiveness(b, test.StressModeRedis) }
func BenchmarkStressLiveness_Mongo(b *testing.B)    { runStressLiveness(b, test.StressModeMongo) }
func BenchmarkStressLiveness_Postgres(b *testing.B) { runStressLiveness(b, test.StressModePostgres) }

func BenchmarkStressReadiness_Redis(b *testing.B)    { runStressReadiness(b, test.StressModeRedis) }
func BenchmarkStressReadiness_Mongo(b *testing.B)    { runStressReadiness(b, test.StressModeMongo) }
func BenchmarkStressReadiness_Postgres(b *testing.B) { runStressReadiness(b, test.StressModePostgres) }

func stressHealthBenchmarks() []test.StressBenchEntry {
	const livenessVol = "1 probe"
	const readinessVol = "4 probes"
	return []test.StressBenchEntry{
		{Name: "BenchmarkStressLiveness_Redis", Route: "GET /healthz", Mode: test.StressModeRedis, Volume: livenessVol, Fn: BenchmarkStressLiveness_Redis},
		{Name: "BenchmarkStressLiveness_Mongo", Route: "GET /healthz", Mode: test.StressModeMongo, Volume: livenessVol, Fn: BenchmarkStressLiveness_Mongo},
		{Name: "BenchmarkStressLiveness_Postgres", Route: "GET /healthz", Mode: test.StressModePostgres, Volume: livenessVol, Fn: BenchmarkStressLiveness_Postgres},

		{Name: "BenchmarkStressReadiness_Redis", Route: "GET /readyz", Mode: test.StressModeRedis, Volume: readinessVol, Fn: BenchmarkStressReadiness_Redis},
		{Name: "BenchmarkStressReadiness_Mongo", Route: "GET /readyz", Mode: test.StressModeMongo, Volume: readinessVol, Fn: BenchmarkStressReadiness_Mongo},
		{Name: "BenchmarkStressReadiness_Postgres", Route: "GET /readyz", Mode: test.StressModePostgres, Volume: readinessVol, Fn: BenchmarkStressReadiness_Postgres},
	}
}
