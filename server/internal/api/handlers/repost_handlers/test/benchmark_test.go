package repost_handlers_benchmark_test

import (
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
)

func TestRunAllBenchmarks(t *testing.T) {
	test.WriteBaseBenchmarkReport(t, "repost_handlers", baseRepostBenchmarks())
	test.WriteStressBenchmarkReport(t, "repost_handlers", stressRepostBenchmarks())
}

func BenchmarkAll(b *testing.B) {
	for _, entry := range baseRepostBenchmarks() {
		b.Run(entry.Name, entry.Fn)
	}
	for _, entry := range stressRepostBenchmarks() {
		b.Run(entry.Name, entry.Fn)
	}
}
