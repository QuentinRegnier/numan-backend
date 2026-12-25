package saved_handlers_benchmark_test

import "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"

func baseSavedBenchmarks() []test.BaseBenchEntry {
	return []test.BaseBenchEntry{
		{Name: "BenchmarkGetSavedPostsHandler", Route: "POST /saved/get", Fn: BenchmarkGetSavedPostsHandler},
		{Name: "BenchmarkSavePostHandler", Route: "POST /saved/set", Fn: BenchmarkSavePostHandler},
		{Name: "BenchmarkUnsavePostHandler", Route: "DELETE /saved/delete", Fn: BenchmarkUnsavePostHandler},
	}
}
