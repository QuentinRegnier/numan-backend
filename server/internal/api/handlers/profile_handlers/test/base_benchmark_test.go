package profile_handlers_benchmark_test

import "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"

func baseProfileBenchmarks() []test.BaseBenchEntry {
	return []test.BaseBenchEntry{
		{Name: "BenchmarkGetProfileHandler", Route: "POST /profile/get", Fn: BenchmarkGetProfileHandler},
	}
}
