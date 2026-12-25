package conversation_handlers_benchmark_test

import (
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
)

func TestRunAllBenchmarks(t *testing.T) {
	test.WriteBaseBenchmarkReport(t, "conversation_handlers", baseConversationBenchmarks())
	test.WriteStressBenchmarkReport(t, "conversation_handlers", stressConversationBenchmarks())
}

func BenchmarkAll(b *testing.B) {
	for _, entry := range baseConversationBenchmarks() {
		b.Run(entry.Name, entry.Fn)
	}
	for _, entry := range stressConversationBenchmarks() {
		b.Run(entry.Name, entry.Fn)
	}
}
