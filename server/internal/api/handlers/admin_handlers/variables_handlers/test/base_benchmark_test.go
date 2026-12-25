package variables_handlers_benchmark_test

import "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"

func baseVariablesBenchmarks() []test.BaseBenchEntry {
	return []test.BaseBenchEntry{
		{Name: "BenchmarkGetVariablesHandler", Route: "GET /admin/variables/get", Fn: BenchmarkGetVariablesHandler},
		{Name: "BenchmarkUpdateVariablesHandler", Route: "PATCH /admin/variables/update", Fn: BenchmarkUpdateVariablesHandler},
	}
}
