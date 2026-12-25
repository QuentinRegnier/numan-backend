package security_handlers_benchmark_test

import (
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
)

func TestRunAllBenchmarks(t *testing.T) {
	test.WriteBaseBenchmarkReport(t, "security_handlers", baseSecurityBenchmarks())
	test.WriteStressBenchmarkReport(t, "security_handlers", stressSecurityBenchmarks())
}

func BenchmarkAll(b *testing.B) {
	for _, e := range baseSecurityBenchmarks() {
		b.Run(e.Name, e.Fn)
	}
	for _, e := range stressSecurityBenchmarks() {
		b.Run(e.Name, e.Fn)
	}
}
