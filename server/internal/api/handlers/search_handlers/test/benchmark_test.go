package search_handlers_benchmark_test

import (
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
)

func TestRunAllBenchmarks(t *testing.T) {
	test.WriteBaseBenchmarkReport(t, "search_handlers", baseSearchBenchmarks())
	test.WriteStressBenchmarkReport(t, "search_handlers", stressSearchBenchmarks())
}

func BenchmarkAll(b *testing.B) {
	for _, entry := range baseSearchBenchmarks() {
		b.Run("base/"+entry.Name, entry.Fn)
	}
	for _, entry := range stressSearchBenchmarks() {
		b.Run("stress/"+entry.Name+"/"+entry.Mode, entry.Fn)
	}
}
