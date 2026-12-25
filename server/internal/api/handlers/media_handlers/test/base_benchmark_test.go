package media_handlers_benchmark_test

import "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"

func baseMediaBenchmarks() []test.BaseBenchEntry {
	return []test.BaseBenchEntry{
		{Name: "BenchmarkSignMediaHandler", Route: "POST /media/sign", Fn: BenchmarkSignMediaHandler},
	}
}
