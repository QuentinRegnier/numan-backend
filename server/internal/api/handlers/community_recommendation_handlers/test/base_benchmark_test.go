package community_recommendation_handlers_benchmark_test

import "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"

func baseCommunityRecoBenchmarks() []test.BaseBenchEntry {
	return []test.BaseBenchEntry{
		{Name: "BenchmarkGetCommunityRecommendationsHandler", Route: "POST /communities/recommendations", Fn: BenchmarkGetCommunityRecommendationsHandler},
		{Name: "BenchmarkPinCommunityHandler", Route: "POST /admin/communities/pin", Fn: BenchmarkPinCommunityHandler},
		{Name: "BenchmarkSetPartnerHandler", Route: "POST /admin/communities/partner", Fn: BenchmarkSetPartnerHandler},
		{Name: "BenchmarkUnpinCommunityHandler", Route: "POST /admin/communities/unpin", Fn: BenchmarkUnpinCommunityHandler},
	}
}
