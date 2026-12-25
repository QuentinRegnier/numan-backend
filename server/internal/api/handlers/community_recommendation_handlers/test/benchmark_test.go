package community_recommendation_handlers_benchmark_test

import (
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
)

func TestRunAllBenchmarks(t *testing.T) {
	test.WriteBaseBenchmarkReport(t, "community_recommendation_handlers", baseCommunityRecoBenchmarks())
	test.WriteStressBenchmarkReport(t, "community_recommendation_handlers", stressCommunityRecoBenchmarks())
}

func BenchmarkAll(b *testing.B) {
	for _, entry := range baseCommunityRecoBenchmarks() {
		b.Run("base/"+entry.Name, entry.Fn)
	}
	for _, entry := range stressCommunityRecoBenchmarks() {
		b.Run("stress/"+entry.Name+"/"+entry.Mode, entry.Fn)
	}
}
