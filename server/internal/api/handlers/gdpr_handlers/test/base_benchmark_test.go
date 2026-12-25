package gdpr_handlers_benchmark_test

import "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"

func baseGDPRBenchmarks() []test.BaseBenchEntry {
	return []test.BaseBenchEntry{
		{Name: "BenchmarkRequestAccountDeletionHandler", Route: "DELETE /users/me", Fn: BenchmarkRequestAccountDeletionHandler},
		{Name: "BenchmarkCancelAccountDeletionHandler", Route: "POST /users/me/cancel-deletion", Fn: BenchmarkCancelAccountDeletionHandler},
		{Name: "BenchmarkGetDeletionStatusHandler", Route: "GET /users/me/deletion-status", Fn: BenchmarkGetDeletionStatusHandler},
	}
}
