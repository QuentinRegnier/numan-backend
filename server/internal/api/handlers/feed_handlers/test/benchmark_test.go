package feed_handler_benchmark_test

import (
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
)

func TestRunAllBenchmarks(t *testing.T) {
	test.WriteBaseBenchmarkReport(t, "feed_handlers", baseFeedBenchmarks())
	test.WriteStressBenchmarkReport(t, "feed_handlers", stressFeedBenchmarks())
}

func BenchmarkAll(b *testing.B) {
	for _, entry := range baseFeedBenchmarks() {
		b.Run("base/"+entry.Name, entry.Fn)
	}
	for _, entry := range stressFeedBenchmarks() {
		b.Run("stress/"+entry.Name+"/"+entry.Mode, entry.Fn)
	}
}
