package message_handlers_benchmark_test

import "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"

func baseMessageBenchmarks() []test.BaseBenchEntry {
	return []test.BaseBenchEntry{
		{Name: "BenchmarkGetMessageReactionsHandler", Route: "POST /messages/reactions/list", Fn: BenchmarkGetMessageReactionsHandler},
		{Name: "BenchmarkGetMessagesHandler", Route: "POST /messages/get", Fn: BenchmarkGetMessagesHandler},
	}
}
