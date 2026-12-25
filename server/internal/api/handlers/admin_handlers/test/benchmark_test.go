package admin_handlers_benchmark_test

import (
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
)

func TestRunAllBenchmarks(t *testing.T) {
	test.WriteBaseBenchmarkReport(t, "admin_handlers", baseAdminBenchmarks())
	test.WriteStressBenchmarkReport(t, "admin_handlers", stressAdminBenchmarks())
}

func BenchmarkAll(b *testing.B) {
	for _, entry := range baseAdminBenchmarks() {
		b.Run(entry.Name, entry.Fn)
	}
	for _, entry := range stressAdminBenchmarks() {
		b.Run(entry.Name, entry.Fn)
	}
}
