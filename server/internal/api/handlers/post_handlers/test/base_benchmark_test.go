package post_handlers_benchmark_test

import "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"

func basePostBenchmarks() []test.BaseBenchEntry {
	return []test.BaseBenchEntry{
		{Name: "BenchmarkCreatePostHandler", Route: "POST /posts/set", Fn: BenchmarkCreatePostHandler},
		{Name: "BenchmarkDeletePostHandler", Route: "DELETE /posts/delete", Fn: BenchmarkDeletePostHandler},
		{Name: "BenchmarkGetPostHandler", Route: "POST /posts/get", Fn: BenchmarkGetPostHandler},
		{Name: "BenchmarkGetUserPostsHandler", Route: "POST /posts/user/get", Fn: BenchmarkGetUserPostsHandler},
		{Name: "BenchmarkUpdatePostHandler", Route: "PUT /posts/update", Fn: BenchmarkUpdatePostHandler},
	}
}
