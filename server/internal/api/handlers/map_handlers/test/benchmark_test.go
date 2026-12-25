package map_handlers_benchmark_test

import (
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
)

func TestRunAllBenchmarks(t *testing.T) {
	test.WriteBaseBenchmarkReport(t, "map_handlers", baseMapBenchmarks())
	test.WriteStressBenchmarkReport(t, "map_handlers", stressMapBenchmarks())
}

func BenchmarkAll(b *testing.B) {
	for _, entry := range baseMapBenchmarks() {
		b.Run("base/"+entry.Name, entry.Fn)
	}
	for _, entry := range stressMapBenchmarks() {
		b.Run("stress/"+entry.Name+"/"+entry.Mode, entry.Fn)
	}
}
