package like_handlers_benchmark_test

import (
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
)

func TestRunAllBenchmarks(t *testing.T) {
	test.WriteBaseBenchmarkReport(t, "like_handlers", baseLikeBenchmarks())
	test.WriteStressBenchmarkReport(t, "like_handlers", stressLikeBenchmarks())
}

func BenchmarkAll(b *testing.B) {
	for _, entry := range baseLikeBenchmarks() {
		b.Run(entry.Name, entry.Fn)
	}
	for _, entry := range stressLikeBenchmarks() {
		b.Run(entry.Name, entry.Fn)
	}
}
