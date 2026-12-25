package admin_handlers_benchmark_test

import "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"

func baseAdminBenchmarks() []test.BaseBenchEntry {
	return []test.BaseBenchEntry{
		{Name: "BenchmarkAdminHardBanHandler", Route: "POST /admin/moderation/hard-ban", Fn: BenchmarkAdminHardBanHandler},
		{Name: "BenchmarkGetClusterTopologyHandler", Route: "GET /admin/cluster/topology", Fn: BenchmarkGetClusterTopologyHandler},
		{Name: "BenchmarkGetDelegationSwitchHandler", Route: "GET /admin/moderation/delegation-switch", Fn: BenchmarkGetDelegationSwitchHandler},
		{Name: "BenchmarkSetDelegationSwitchHandler", Route: "POST /admin/moderation/delegation-switch", Fn: BenchmarkSetDelegationSwitchHandler},
		{Name: "BenchmarkGetSchedulerJobsHandler", Route: "POST /admin/scheduler/jobs", Fn: BenchmarkGetSchedulerJobsHandler},
		{Name: "BenchmarkGetTelemetryOverviewHandler", Route: "POST /admin/telemetry/overview", Fn: BenchmarkGetTelemetryOverviewHandler},
		{Name: "BenchmarkPauseSchedulerHandler", Route: "POST /admin/scheduler/pause", Fn: BenchmarkPauseSchedulerHandler},
		{Name: "BenchmarkResumeSchedulerHandler", Route: "POST /admin/scheduler/resume", Fn: BenchmarkResumeSchedulerHandler},
		{Name: "BenchmarkTriggerSchedulerJobHandler", Route: "POST /admin/scheduler/jobs/trigger", Fn: BenchmarkTriggerSchedulerJobHandler},
		{Name: "BenchmarkResolveAdminAuditHandler", Route: "POST /admin/moderation/audit/resolve", Fn: BenchmarkResolveAdminAuditHandler},
		{Name: "BenchmarkCreateLegalHoldHandler", Route: "POST /admin/gdpr/legal-hold", Fn: BenchmarkCreateLegalHoldHandler},
		{Name: "BenchmarkReleaseLegalHoldHandler", Route: "POST /admin/gdpr/legal-hold/release", Fn: BenchmarkReleaseLegalHoldHandler},
		{Name: "BenchmarkGeneratePHAROSPackageHandler", Route: "POST /admin/moderation/pharos-package", Fn: BenchmarkGeneratePHAROSPackageHandler},
		{Name: "BenchmarkStartVisualSearchHandler", Route: "POST /admin/media/visual-search", Fn: BenchmarkStartVisualSearchHandler},
		{Name: "BenchmarkExpandVisualSearchHandler", Route: "POST /admin/media/visual-search/:search_id/expand", Fn: BenchmarkExpandVisualSearchHandler},
		{Name: "BenchmarkBulkModerateVisualMatchesHandler", Route: "POST /admin/media/visual-search/:search_id/moderate", Fn: BenchmarkBulkModerateVisualMatchesHandler},
		{Name: "BenchmarkPreserveVisualMatchesHandler", Route: "POST /admin/media/visual-search/:search_id/preserve", Fn: BenchmarkPreserveVisualMatchesHandler},
	}
}
