package member_handlers_benchmark_test

import (
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
)

func TestRunAllBenchmarks(t *testing.T) {
	test.WriteBaseBenchmarkReport(t, "member_handlers", baseMemberBenchmarks())
	test.WriteStressBenchmarkReport(t, "member_handlers", stressMemberBenchmarks())
}

func BenchmarkAll(b *testing.B) {
	for _, entry := range baseMemberBenchmarks() {
		b.Run(entry.Name, entry.Fn)
	}
	for _, entry := range stressMemberBenchmarks() {
		b.Run(entry.Name, entry.Fn)
	}
}
