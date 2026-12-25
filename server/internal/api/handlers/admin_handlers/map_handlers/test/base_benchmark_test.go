package admin_map_handlers_benchmark_test

import "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"

func baseAdminMapBenchmarks() []test.BaseBenchEntry {
	return []test.BaseBenchEntry{
		{Name: "BenchmarkSetPOIHandler", Route: "POST /admin/map/poi/set", Fn: BenchmarkSetPOIHandler},
		{Name: "BenchmarkUpdatePOIHandler", Route: "PUT /admin/map/poi/update", Fn: BenchmarkUpdatePOIHandler},
		{Name: "BenchmarkDeletePOIHandler", Route: "DELETE /admin/map/poi/delete", Fn: BenchmarkDeletePOIHandler},
		{Name: "BenchmarkImportPOIsHandler", Route: "POST /admin/map/poi/import", Fn: BenchmarkImportPOIsHandler},
	}
}
