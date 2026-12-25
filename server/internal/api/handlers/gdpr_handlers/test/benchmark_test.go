package gdpr_handlers_benchmark_test

import (
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
)

func TestRunAllBenchmarks(t *testing.T) {
	test.WriteBaseBenchmarkReport(t, "gdpr_handlers", baseGDPRBenchmarks())
	test.WriteStressBenchmarkReport(t, "gdpr_handlers", stressGDPRBenchmarks())
}

func BenchmarkAll(b *testing.B) {
	for _, entry := range baseGDPRBenchmarks() {
		b.Run(entry.Name, entry.Fn)
	}
	for _, entry := range stressGDPRBenchmarks() {
		b.Run(entry.Name, entry.Fn)
	}
}
