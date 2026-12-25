package user_recommendation_handlers_benchmark_test

import (
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
)

func TestRunAllBenchmarks(t *testing.T) {
	test.WriteBaseBenchmarkReport(t, "user_recommendation_handlers", baseUserRecommendationBenchmarks())
	test.WriteStressBenchmarkReport(t, "user_recommendation_handlers", stressUserRecommendationBenchmarks())
}

func BenchmarkAll(b *testing.B) {
	for _, e := range baseUserRecommendationBenchmarks() {
		b.Run(e.Name, e.Fn)
	}
	for _, e := range stressUserRecommendationBenchmarks() {
		b.Run(e.Name, e.Fn)
	}
}
