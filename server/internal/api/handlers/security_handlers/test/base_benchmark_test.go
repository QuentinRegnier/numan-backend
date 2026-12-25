package security_handlers_benchmark_test

import "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"

func baseSecurityBenchmarks() []test.BaseBenchEntry {
	return []test.BaseBenchEntry{
		{Name: "BenchmarkRefreshJWT", Route: "POST /refresh/jwt", Fn: BenchmarkRefreshJWT},
		{Name: "BenchmarkRefreshMaster", Route: "POST /refresh/master", Fn: BenchmarkRefreshMaster},
	}
}
