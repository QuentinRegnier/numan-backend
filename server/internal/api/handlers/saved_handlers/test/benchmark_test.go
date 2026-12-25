package saved_handlers_benchmark_test

import (
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
)

func TestRunAllBenchmarks(t *testing.T) {
	test.WriteBaseBenchmarkReport(t, "saved_handlers", baseSavedBenchmarks())
	test.WriteStressBenchmarkReport(t, "saved_handlers", stressSavedBenchmarks())
}

func BenchmarkAll(b *testing.B) {
	for _, entry := range baseSavedBenchmarks() {
		b.Run(entry.Name, entry.Fn)
	}
	for _, entry := range stressSavedBenchmarks() {
		b.Run(entry.Name, entry.Fn)
	}
}
