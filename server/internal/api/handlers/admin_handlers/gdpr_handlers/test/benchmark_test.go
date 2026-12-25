package gdpr_handlers_benchmark_test

import (
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
)

func TestRunAllBenchmarks(t *testing.T) {
	test.WriteBaseBenchmarkReport(t, "admin_handlers/gdpr_handlers", baseAdminGDPRBenchmarks())
	test.WriteStressBenchmarkReport(t, "admin_handlers/gdpr_handlers", stressAdminGDPRBenchmarks())
}

func BenchmarkAll(b *testing.B) {
	for _, entry := range baseAdminGDPRBenchmarks() {
		b.Run(entry.Name, entry.Fn)
	}
	for _, entry := range stressAdminGDPRBenchmarks() {
		b.Run(entry.Name, entry.Fn)
	}
}
