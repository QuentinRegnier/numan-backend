package admin_map_handlers_benchmark_test

import (
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
)

func TestRunAllBenchmarks(t *testing.T) {
	test.WriteBaseBenchmarkReport(t, "admin_handlers/map_handlers", baseAdminMapBenchmarks())
	test.WriteStressBenchmarkReport(t, "admin_handlers/map_handlers", stressAdminMapBenchmarks())
}

func BenchmarkAll(b *testing.B) {
	for _, entry := range baseAdminMapBenchmarks() {
		b.Run(entry.Name, entry.Fn)
	}
	for _, entry := range stressAdminMapBenchmarks() {
		b.Run(entry.Name, entry.Fn)
	}
}
