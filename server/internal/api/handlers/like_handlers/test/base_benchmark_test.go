package like_handlers_benchmark_test

import "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"

func baseLikeBenchmarks() []test.BaseBenchEntry {
	return []test.BaseBenchEntry{
		{Name: "BenchmarkGetPostLikesHandler", Route: "POST /like/post/get", Fn: BenchmarkGetPostLikesHandler},
		{Name: "BenchmarkLikeCommentHandler", Route: "POST /like/comment/set", Fn: BenchmarkLikeCommentHandler},
		{Name: "BenchmarkLikeCommentHandler_Toggle", Route: "POST /like/comment/set", Fn: BenchmarkLikeCommentHandler_Toggle},
		{Name: "BenchmarkLikePostHandler", Route: "POST /like/post/set", Fn: BenchmarkLikePostHandler},
		{Name: "BenchmarkLikePostHandler_Toggle", Route: "POST /like/post/set", Fn: BenchmarkLikePostHandler_Toggle},
	}
}
