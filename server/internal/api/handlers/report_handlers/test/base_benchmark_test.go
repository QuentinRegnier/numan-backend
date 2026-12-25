package report_handlers_benchmark_test

import "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"

func baseReportBenchmarks() []test.BaseBenchEntry {
	return []test.BaseBenchEntry{
		{Name: "BenchmarkCreateReportHandler", Route: "POST /report (L1 miss baseline)", Fn: BenchmarkCreateReportHandler},
		{Name: "BenchmarkCreateReportHandler_RedisL1Hit", Route: "POST /report (L1 hit, same post)", Fn: BenchmarkCreateReportHandler_RedisL1Hit},
		{Name: "BenchmarkCreateReportHandler_RedisL1Hit_DistinctPosts", Route: "POST /report (L1 hit, new post)", Fn: BenchmarkCreateReportHandler_RedisL1Hit_DistinctPosts},
		{Name: "BenchmarkCreateReportHandler_UserTarget_L1Hit", Route: "POST /report (target=user, L1)", Fn: BenchmarkCreateReportHandler_UserTarget_L1Hit},
		{Name: "BenchmarkCreateReportHandler_Batch20Targets_L1Hit", Route: "POST /report (batch 20 posts)", Fn: BenchmarkCreateReportHandler_Batch20Targets_L1Hit},
		{Name: "BenchmarkCreateReportHandler_ShadowbanPath_L1Hit", Route: "POST /report (VIP shadowban)", Fn: BenchmarkCreateReportHandler_ShadowbanPath_L1Hit},
		{Name: "BenchmarkCreateReportHandler_PostgresL3Fallback", Route: "POST /report (L1->L2->L3 PG)", Fn: BenchmarkCreateReportHandler_PostgresL3Fallback},
		{Name: "BenchmarkCreateReportHandler_InvalidPayload", Route: "POST /report (400 invalid JSON)", Fn: BenchmarkCreateReportHandler_InvalidPayload},
	}
}
