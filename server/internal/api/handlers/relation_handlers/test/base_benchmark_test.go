package relation_handlers_benchmark_test

import "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"

func baseRelationBenchmarks() []test.BaseBenchEntry {
	return []test.BaseBenchEntry{
		{Name: "BenchmarkBlockHandler", Route: "POST /block/set", Fn: BenchmarkBlockHandler},
		{Name: "BenchmarkUnBlockHandler", Route: "DELETE /block/delete", Fn: BenchmarkUnBlockHandler},
		{Name: "BenchmarkFollowHandler", Route: "POST /follow/set", Fn: BenchmarkFollowHandler},
		{Name: "BenchmarkUnFollowHandler", Route: "DELETE /follow/delete", Fn: BenchmarkUnFollowHandler},
		{Name: "BenchmarkFriendHandler", Route: "POST /friend/set", Fn: BenchmarkFriendHandler},
		{Name: "BenchmarkUnFriendHandler", Route: "DELETE /friend/delete", Fn: BenchmarkUnFriendHandler},
		{Name: "BenchmarkGetBlockedUsersHandler", Route: "POST /block/get", Fn: BenchmarkGetBlockedUsersHandler},
		{Name: "BenchmarkGetFollowersHandler", Route: "POST /follow/get", Fn: BenchmarkGetFollowersHandler},
		{Name: "BenchmarkGetFriendsHandler", Route: "POST /friend/get", Fn: BenchmarkGetFriendsHandler},
	}
}
