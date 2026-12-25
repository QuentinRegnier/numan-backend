package health_handlers_benchmark_test

import (
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
)

func TestRunAllBenchmarks(t *testing.T) {
	test.WriteBaseBenchmarkReport(t, "health_handlers", baseHealthBenchmarks())
	test.WriteStressBenchmarkReport(t, "health_handlers", stressHealthBenchmarks())
}

func BenchmarkAll(b *testing.B) {
	for _, entry := range baseHealthBenchmarks() {
		b.Run(entry.Name, entry.Fn)
	}
	for _, entry := range stressHealthBenchmarks() {
		b.Run(entry.Name, entry.Fn)
	}
}
