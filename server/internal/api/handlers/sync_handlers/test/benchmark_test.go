package sync_handlers_benchmark_test

import (
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
)

func TestRunAllBenchmarks(t *testing.T) {
	test.WriteBaseBenchmarkReport(t, "sync_handlers", baseSyncBenchmarks())
	test.WriteStressBenchmarkReport(t, "sync_handlers", stressSyncBenchmarks())
}

func BenchmarkAll(b *testing.B) {
	for _, e := range baseSyncBenchmarks() {
		b.Run(e.Name, e.Fn)
	}
	for _, e := range stressSyncBenchmarks() {
		b.Run(e.Name, e.Fn)
	}
}
