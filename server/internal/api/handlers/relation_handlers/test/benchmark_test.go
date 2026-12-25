package relation_handlers_benchmark_test

import (
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
)

func TestRunAllBenchmarks(t *testing.T) {
	test.WriteBaseBenchmarkReport(t, "relation_handlers", baseRelationBenchmarks())
	test.WriteStressBenchmarkReport(t, "relation_handlers", stressRelationBenchmarks())
}

func BenchmarkAll(b *testing.B) {
	for _, entry := range baseRelationBenchmarks() {
		b.Run(entry.Name, entry.Fn)
	}
	for _, entry := range stressRelationBenchmarks() {
		b.Run(entry.Name, entry.Fn)
	}
}
