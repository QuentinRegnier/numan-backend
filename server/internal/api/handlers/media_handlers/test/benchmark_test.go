package media_handlers_benchmark_test

import (
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
)

func TestRunAllBenchmarks(t *testing.T) {
	test.WriteBaseBenchmarkReport(t, "media_handlers", baseMediaBenchmarks())
	test.WriteStressBenchmarkReport(t, "media_handlers", stressMediaBenchmarks())
}

func BenchmarkAll(b *testing.B) {
	for _, entry := range baseMediaBenchmarks() {
		b.Run(entry.Name, entry.Fn)
	}
	for _, entry := range stressMediaBenchmarks() {
		b.Run(entry.Name, entry.Fn)
	}
}
