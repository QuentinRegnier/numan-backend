package moderation_handlers_benchmark_test

import (
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
)

func TestRunAllBenchmarks(t *testing.T) {
	test.WriteBaseBenchmarkReport(t, "moderation_handlers", baseModerationBenchmarks())
	test.WriteStressBenchmarkReport(t, "moderation_handlers", stressModerationBenchmarks())
}

func BenchmarkAll(b *testing.B) {
	for _, entry := range baseModerationBenchmarks() {
		b.Run("base/"+entry.Name, entry.Fn)
	}
	for _, entry := range stressModerationBenchmarks() {
		b.Run("stress/"+entry.Name+"/"+entry.Mode, entry.Fn)
	}
}
