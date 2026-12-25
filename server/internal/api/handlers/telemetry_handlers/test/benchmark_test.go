package telemetry_handlers_benchmark_test

import (
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
)

func TestRunAllBenchmarks(t *testing.T) {
	test.WriteBaseBenchmarkReport(t, "telemetry_handlers", baseTelemetryBenchmarks())
	test.WriteStressBenchmarkReport(t, "telemetry_handlers", stressTelemetryBenchmarks())
}

func BenchmarkAll(b *testing.B) {
	for _, e := range baseTelemetryBenchmarks() {
		b.Run(e.Name, e.Fn)
	}
	for _, e := range stressTelemetryBenchmarks() {
		b.Run(e.Name, e.Fn)
	}
}
