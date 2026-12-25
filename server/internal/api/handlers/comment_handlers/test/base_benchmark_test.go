package comment_handlers_benchmark_test

import "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"

func baseCommentBenchmarks() []test.BaseBenchEntry {
	return []test.BaseBenchEntry{
		{Name: "BenchmarkCreateCommentHandler", Route: "POST /comment/set", Fn: BenchmarkCreateCommentHandler},
		{Name: "BenchmarkDeleteCommentHandler", Route: "DELETE /comment/delete", Fn: BenchmarkDeleteCommentHandler},
		{Name: "BenchmarkGetCommentsHandler", Route: "POST /comment/get", Fn: BenchmarkGetCommentsHandler},
		{Name: "BenchmarkUpdateCommentHandler", Route: "PUT /comment/update", Fn: BenchmarkUpdateCommentHandler},
	}
}
