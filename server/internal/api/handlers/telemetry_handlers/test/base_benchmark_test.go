package telemetry_handlers_benchmark_test

import "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"

func baseTelemetryBenchmarks() []test.BaseBenchEntry {
	return []test.BaseBenchEntry{
		{Name: "BenchmarkSyncTelemetryHandler", Route: "PATCH /sync/telemetry (L1 hit)", Fn: BenchmarkSyncTelemetryHandler},
		{Name: "BenchmarkSyncTelemetryHandler_ColdMiss", Route: "PATCH /sync/telemetry (cold miss)", Fn: BenchmarkSyncTelemetryHandler_ColdMiss},
		{Name: "BenchmarkSyncTelemetryHandler_BatchEvents", Route: "PATCH /sync/telemetry (50 events)", Fn: BenchmarkSyncTelemetryHandler_BatchEvents},
		{Name: "BenchmarkSyncTelemetryStress", Route: "PATCH /sync/telemetry (parallel stress)", Fn: BenchmarkSyncTelemetryStress},
	}
}
