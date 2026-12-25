package health_handlers_benchmark_test

import "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"

func baseHealthBenchmarks() []test.BaseBenchEntry {
	return []test.BaseBenchEntry{
		{Name: "BenchmarkLivenessHandler", Route: "GET /healthz", Fn: BenchmarkLivenessHandler},
		{Name: "BenchmarkReadinessHandler", Route: "GET /readyz", Fn: BenchmarkReadinessHandler},
	}
}
