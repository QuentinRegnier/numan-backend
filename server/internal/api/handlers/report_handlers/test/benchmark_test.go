package report_handlers_benchmark_test

import (
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
)

func TestRunAllBenchmarks(t *testing.T) {
	test.WriteBaseBenchmarkReport(t, "report_handlers", baseReportBenchmarks())
	test.WriteStressBenchmarkReport(t, "report_handlers", stressReportBenchmarks())
}

func BenchmarkAll(b *testing.B) {
	for _, entry := range baseReportBenchmarks() {
		b.Run(entry.Name, entry.Fn)
	}
	for _, entry := range stressReportBenchmarks() {
		b.Run(entry.Name, entry.Fn)
	}
}
