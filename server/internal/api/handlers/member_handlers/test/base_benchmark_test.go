package member_handlers_benchmark_test

import "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"

func baseMemberBenchmarks() []test.BaseBenchEntry {
	return []test.BaseBenchEntry{
		{Name: "BenchmarkAcceptCommunityRequestHandler", Route: "POST /conversation/community/members/requests/accept", Fn: BenchmarkAcceptCommunityRequestHandler},
		{Name: "BenchmarkBanMemberHandler", Route: "DELETE /group/user/ban/set", Fn: BenchmarkBanMemberHandler},
		{Name: "BenchmarkDemoteMemberHandler", Route: "DELETE /group/promote/delete", Fn: BenchmarkDemoteMemberHandler},
		{Name: "BenchmarkGetBannedMembersHandler", Route: "POST /group/user/ban/get", Fn: BenchmarkGetBannedMembersHandler},
		{Name: "BenchmarkGetCommunityRequestsHandler", Route: "POST /conversation/community/members/requests/get", Fn: BenchmarkGetCommunityRequestsHandler},
		{Name: "BenchmarkGetConversationMembersHandler", Route: "POST /conversation/members/get", Fn: BenchmarkGetConversationMembersHandler},
		{Name: "BenchmarkGetMutedMembersHandler", Route: "POST /conversations/members/muted", Fn: BenchmarkGetMutedMembersHandler},
		{Name: "BenchmarkMuteMemberHandler", Route: "POST /conversations/members/mute", Fn: BenchmarkMuteMemberHandler},
		{Name: "BenchmarkPromoteMemberHandler", Route: "POST /group/promote/set", Fn: BenchmarkPromoteMemberHandler},
		{Name: "BenchmarkRefuseCommunityRequestHandler", Route: "POST /conversation/community/members/requests/refusal", Fn: BenchmarkRefuseCommunityRequestHandler},
		{Name: "BenchmarkUnbanMembersHandler", Route: "POST /group/user/ban/delete", Fn: BenchmarkUnbanMembersHandler},
		{Name: "BenchmarkUpdateMemberSettingsHandler", Route: "PATCH /conversation/settings", Fn: BenchmarkUpdateMemberSettingsHandler},
	}
}
