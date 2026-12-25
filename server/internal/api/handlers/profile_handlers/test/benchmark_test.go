package profile_handlers_benchmark_test

import (
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
)

func TestRunAllBenchmarks(t *testing.T) {
	test.WriteBaseBenchmarkReport(t, "profile_handlers", baseProfileBenchmarks())
	test.WriteStressBenchmarkReport(t, "profile_handlers", stressProfileBenchmarks())
}

func BenchmarkAll(b *testing.B) {
	for _, entry := range baseProfileBenchmarks() {
		b.Run(entry.Name, entry.Fn)
	}
	for _, entry := range stressProfileBenchmarks() {
		b.Run(entry.Name, entry.Fn)
	}
}
