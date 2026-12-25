package sync_handlers_benchmark_test

import "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"

func baseSyncBenchmarks() []test.BaseBenchEntry {
	return []test.BaseBenchEntry{
		{Name: "BenchmarkGetDeltasHandler", Route: "POST /sync/deltas", Fn: BenchmarkGetDeltasHandler},
		{Name: "BenchmarkSyncActivityHandler", Route: "POST /sync/activity", Fn: BenchmarkSyncActivityHandler},
		{Name: "BenchmarkSyncIdentityHandler", Route: "POST /sync/identity", Fn: BenchmarkSyncIdentityHandler},
		{Name: "BenchmarkSyncInboxHandler", Route: "POST /sync/inbox", Fn: BenchmarkSyncInboxHandler},
		{Name: "BenchmarkSyncMessagesHandler", Route: "POST /sync/messages", Fn: BenchmarkSyncMessagesHandler},
	}
}
