package two_factor_handlers_benchmark_test

import (
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
)

func TestRunAllBenchmarks(t *testing.T) {
	test.WriteBaseBenchmarkReport(t, "two_factor_handlers", baseTwoFactorBenchmarks())
	test.WriteStressBenchmarkReport(t, "two_factor_handlers", stressTwoFactorBenchmarks())
}

func BenchmarkAll(b *testing.B) {
	for _, e := range baseTwoFactorBenchmarks() {
		b.Run(e.Name, e.Fn)
	}
	for _, e := range stressTwoFactorBenchmarks() {
		b.Run(e.Name, e.Fn)
	}
}
