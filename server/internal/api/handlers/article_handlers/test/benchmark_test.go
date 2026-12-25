package article_handlers_benchmark_test

import (
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
)

func TestRunAllBenchmarks(t *testing.T) {
	test.WriteBaseBenchmarkReport(t, "article_handlers", baseArticleBenchmarks())
	test.WriteStressBenchmarkReport(t, "article_handlers", stressArticleBenchmarks())
}

func BenchmarkAll(b *testing.B) {
	for _, entry := range baseArticleBenchmarks() {
		b.Run(entry.Name, entry.Fn)
	}
	for _, entry := range stressArticleBenchmarks() {
		b.Run(entry.Name, entry.Fn)
	}
}
