package admin_handlers_benchmark_test

import "testing"

func allAdminBenchmarks() []benchEntry {
	return []benchEntry{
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
		{Name: "BenchmarkGetVariablesHandler", Route: "GET /admin/variables/get", Fn: BenchmarkGetVariablesHandler},
		{Name: "BenchmarkUpdateVariablesHandler", Route: "PATCH /admin/variables/update", Fn: BenchmarkUpdateVariablesHandler},
		{Name: "BenchmarkCreateArticleHandler", Route: "POST /admin/articles/create", Fn: BenchmarkCreateArticleHandler},
		{Name: "BenchmarkUpdateArticleHandler", Route: "PUT /admin/articles/update", Fn: BenchmarkUpdateArticleHandler},
		{Name: "BenchmarkDeleteArticleHandler", Route: "DELETE /admin/articles/delete", Fn: BenchmarkDeleteArticleHandler},
		{Name: "BenchmarkUploadArticleAssetHandler", Route: "POST /admin/articles/media/upload", Fn: BenchmarkUploadArticleAssetHandler},
	}
}

func TestRunAllBenchmarks(t *testing.T) {
	runAndWriteBenchmarkReport(t, "admin_handlers", allAdminBenchmarks())
}

func BenchmarkAll(b *testing.B) {
	for _, entry := range allAdminBenchmarks() {
		b.Run(entry.Name, entry.Fn)
	}
}
