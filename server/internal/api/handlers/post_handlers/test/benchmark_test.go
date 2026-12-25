package post_handlers_benchmark_test

import (
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
)

func TestRunAllBenchmarks(t *testing.T) {
	test.WriteBaseBenchmarkReport(t, "post_handlers", basePostBenchmarks())
	test.WriteStressBenchmarkReport(t, "post_handlers", stressPostBenchmarks())
}

func BenchmarkAll(b *testing.B) {
	for _, entry := range basePostBenchmarks() {
		b.Run(entry.Name, entry.Fn)
	}
	for _, entry := range stressPostBenchmarks() {
		b.Run(entry.Name, entry.Fn)
	}
}
