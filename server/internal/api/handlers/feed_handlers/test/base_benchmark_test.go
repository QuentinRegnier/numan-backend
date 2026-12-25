package feed_handler_benchmark_test

import "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"

func baseFeedBenchmarks() []test.BaseBenchEntry {
	return []test.BaseBenchEntry{
		{Name: "BenchmarkGetFeedHandler_ForceFullRegen", Route: "POST /feed/get/force", Fn: BenchmarkGetFeedHandler_ForceFullRegen},
		{Name: "BenchmarkGetFeedHandler_BufferHit", Route: "POST /feed/get", Fn: BenchmarkGetFeedHandler_BufferHit},
		{Name: "BenchmarkGetFeedHandler_ScrollExtension", Route: "POST /feed/get (scroll)", Fn: BenchmarkGetFeedHandler_ScrollExtension},
	}
}
