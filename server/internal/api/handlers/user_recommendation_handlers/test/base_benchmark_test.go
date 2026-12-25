package user_recommendation_handlers_benchmark_test

import "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"

func baseUserRecommendationBenchmarks() []test.BaseBenchEntry {
	return []test.BaseBenchEntry{
		{Name: "BenchmarkGetUserRecommendationsHandler", Route: "POST /users/recommendations", Fn: BenchmarkGetUserRecommendationsHandler},
		{Name: "BenchmarkGetUserRecommendationsHandlerWithAvatarsAndPresence", Route: "POST /users/recommendations (avatars+presence)", Fn: BenchmarkGetUserRecommendationsHandlerWithAvatarsAndPresence},
		{Name: "BenchmarkGetUserRecommendationsHandlerCacheMiss", Route: "POST /users/recommendations (cache miss)", Fn: BenchmarkGetUserRecommendationsHandlerCacheMiss},
		{Name: "BenchmarkForceUserRecommendationsHandler", Route: "POST /users/recommendations/force", Fn: BenchmarkForceUserRecommendationsHandler},
		{Name: "BenchmarkSkipUserRecommendationHandler", Route: "POST /users/recommendations/skips", Fn: BenchmarkSkipUserRecommendationHandler},
	}
}
