package map_handlers_benchmark_test

import "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"

func baseMapBenchmarks() []test.BaseBenchEntry {
	return []test.BaseBenchEntry{
		{Name: "BenchmarkGetPOIsInBBoxHandler", Route: "POST /map/poi/get", Fn: BenchmarkGetPOIsInBBoxHandler},
		{Name: "BenchmarkSetPOIReviewHandler", Route: "POST /map/poi/review/set", Fn: BenchmarkSetPOIReviewHandler},
		{Name: "BenchmarkGetPOIReviewsHandler", Route: "POST /map/poi/review/get", Fn: BenchmarkGetPOIReviewsHandler},
		{Name: "BenchmarkDeletePOIReviewHandler", Route: "DELETE /map/poi/review/delete", Fn: BenchmarkDeletePOIReviewHandler},
	}
}
