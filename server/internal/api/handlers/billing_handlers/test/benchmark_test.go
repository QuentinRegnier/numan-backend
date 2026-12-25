package billing_handlers_benchmark_test

import (
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
)

func TestRunAllBenchmarks(t *testing.T) {
	test.WriteBaseBenchmarkReport(t, "billing_handlers", baseBillingBenchmarks())
	test.WriteStressBenchmarkReport(t, "billing_handlers", stressBillingBenchmarks())
}

func BenchmarkAll(b *testing.B) {
	for _, entry := range baseBillingBenchmarks() {
		b.Run(entry.Name, entry.Fn)
	}
	for _, entry := range stressBillingBenchmarks() {
		b.Run(entry.Name, entry.Fn)
	}
}
