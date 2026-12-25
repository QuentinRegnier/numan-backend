package message_handlers_benchmark_test

import (
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
)

func TestRunAllBenchmarks(t *testing.T) {
	test.WriteBaseBenchmarkReport(t, "message_handlers", baseMessageBenchmarks())
	test.WriteStressBenchmarkReport(t, "message_handlers", stressMessageBenchmarks())
}

func BenchmarkAll(b *testing.B) {
	for _, entry := range baseMessageBenchmarks() {
		b.Run(entry.Name, entry.Fn)
	}
	for _, entry := range stressMessageBenchmarks() {
		b.Run(entry.Name, entry.Fn)
	}
}
