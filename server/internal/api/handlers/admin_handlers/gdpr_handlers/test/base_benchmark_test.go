package gdpr_handlers_benchmark_test

import "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"

func baseAdminGDPRBenchmarks() []test.BaseBenchEntry {
	return []test.BaseBenchEntry{
		{Name: "BenchmarkAdminForceErasureHandler", Route: "POST /admin/gdpr/erasure", Fn: BenchmarkAdminForceErasureHandler},
		{Name: "BenchmarkAdminExportRequisitionHandler", Route: "POST /admin/gdpr/requisition/export", Fn: BenchmarkAdminExportRequisitionHandler},
		{Name: "BenchmarkAdminReplayErasuresHandler", Route: "POST /admin/gdpr/replay-erasures", Fn: BenchmarkAdminReplayErasuresHandler},
		{Name: "BenchmarkAdminRedactMessageHandler", Route: "POST /admin/gdpr/redact-message", Fn: BenchmarkAdminRedactMessageHandler},
	}
}
