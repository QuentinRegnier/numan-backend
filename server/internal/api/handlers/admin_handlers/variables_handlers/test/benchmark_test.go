package variables_handlers_benchmark_test

import (
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
)

func TestRunAllBenchmarks(t *testing.T) {
	test.WriteBaseBenchmarkReport(t, "admin_handlers/variables_handlers", baseVariablesBenchmarks())
	test.WriteStressBenchmarkReport(t, "admin_handlers/variables_handlers", stressVariablesBenchmarks())
}

func BenchmarkAll(b *testing.B) {
	for _, entry := range baseVariablesBenchmarks() {
		b.Run(entry.Name, entry.Fn)
	}
	for _, entry := range stressVariablesBenchmarks() {
		b.Run(entry.Name, entry.Fn)
	}
}
