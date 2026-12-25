package repost_handlers_benchmark_test

import "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"

func baseRepostBenchmarks() []test.BaseBenchEntry {
	return []test.BaseBenchEntry{
		{Name: "BenchmarkCreateRepostHandler", Route: "POST /repost/set", Fn: BenchmarkCreateRepostHandler},
		{Name: "BenchmarkDeleteRepostHandler", Route: "POST /repost/delete", Fn: BenchmarkDeleteRepostHandler},
		{Name: "BenchmarkGetUserRepostsHandler", Route: "POST /repost/user/get", Fn: BenchmarkGetUserRepostsHandler},
	}
}
