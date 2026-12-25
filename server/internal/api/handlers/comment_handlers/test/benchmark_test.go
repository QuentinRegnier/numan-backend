package comment_handlers_benchmark_test

import (
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
)

func TestRunAllBenchmarks(t *testing.T) {
	test.WriteBaseBenchmarkReport(t, "comment_handlers", baseCommentBenchmarks())
	test.WriteStressBenchmarkReport(t, "comment_handlers", stressCommentBenchmarks())
}

func BenchmarkAll(b *testing.B) {
	for _, entry := range baseCommentBenchmarks() {
		b.Run(entry.Name, entry.Fn)
	}
	for _, entry := range stressCommentBenchmarks() {
		b.Run(entry.Name, entry.Fn)
	}
}
