package conversation_handlers_benchmark_test

import "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"

func baseConversationBenchmarks() []test.BaseBenchEntry {
	return []test.BaseBenchEntry{
		{Name: "BenchmarkAddMemberHandler", Route: "POST /group/user/set", Fn: BenchmarkAddMemberHandler},
		{Name: "BenchmarkCreateCommunityHandler", Route: "POST /conversation/community/set", Fn: BenchmarkCreateCommunityHandler},
		{Name: "BenchmarkCreateConversationHandler", Route: "POST /conversation/set", Fn: BenchmarkCreateConversationHandler},
		{Name: "BenchmarkGetConversationsHandler", Route: "POST /conversation/get", Fn: BenchmarkGetConversationsHandler},
		{Name: "BenchmarkGetUserConversationsHandler", Route: "POST /conversation/user/get", Fn: BenchmarkGetUserConversationsHandler},
		{Name: "BenchmarkGetWatermarksHandler", Route: "POST /conversation/watermarks/get", Fn: BenchmarkGetWatermarksHandler},
		{Name: "BenchmarkJoinGroupHandler", Route: "POST /group/join", Fn: BenchmarkJoinGroupHandler},
		{Name: "BenchmarkLeaveConversationHandler", Route: "DELETE /conversation/delete", Fn: BenchmarkLeaveConversationHandler},
		{Name: "BenchmarkPinConversationHandler", Route: "POST /conversation/pin", Fn: BenchmarkPinConversationHandler},
		{Name: "BenchmarkSuggestContactsHandler", Route: "POST /conversation/suggest", Fn: BenchmarkSuggestContactsHandler},
		{Name: "BenchmarkUnpinConversationHandler", Route: "DELETE /conversation/unpin", Fn: BenchmarkUnpinConversationHandler},
		{Name: "BenchmarkUpdateConversationHandler", Route: "PUT /conversation/update", Fn: BenchmarkUpdateConversationHandler},
	}
}
