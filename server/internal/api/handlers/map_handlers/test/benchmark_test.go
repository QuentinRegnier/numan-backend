package map_handlers_benchmark_test

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

type benchEntry struct {
	Name  string
	Route string
	Fn    func(*testing.B)
}

func allMapBenchmarks() []benchEntry {
	return []benchEntry{
		{Name: "BenchmarkGetPOIsInBBoxHandler", Route: "POST /map/poi/get", Fn: BenchmarkGetPOIsInBBoxHandler},
		{Name: "BenchmarkSetPOIReviewHandler", Route: "POST /map/poi/review/set", Fn: BenchmarkSetPOIReviewHandler},
		{Name: "BenchmarkGetPOIReviewsHandler", Route: "POST /map/poi/review/get", Fn: BenchmarkGetPOIReviewsHandler},
		{Name: "BenchmarkDeletePOIReviewHandler", Route: "DELETE /map/poi/review/delete", Fn: BenchmarkDeletePOIReviewHandler},
		{Name: "BenchmarkSetPOIHandler", Route: "POST /admin/map/poi/set", Fn: BenchmarkSetPOIHandler},
		{Name: "BenchmarkUpdatePOIHandler", Route: "PUT /admin/map/poi/update", Fn: BenchmarkUpdatePOIHandler},
		{Name: "BenchmarkDeletePOIHandler", Route: "DELETE /admin/map/poi/delete", Fn: BenchmarkDeletePOIHandler},
		{Name: "BenchmarkImportPOIsHandler", Route: "POST /admin/map/poi/import", Fn: BenchmarkImportPOIsHandler},
	}
}

func TestRunAllBenchmarks(t *testing.T) {
	var sb strings.Builder
	sb.WriteString("====================================================================================================\n")
	sb.WriteString("  BENCHMARK REPORT — map_handlers\n")
	sb.WriteString("====================================================================================================\n")
	sb.WriteString(fmt.Sprintf("%-36s | %-30s | %8s | %12s | %10s | %10s | %10s\n",
		"Benchmark", "Route", "N", "ns/op", "ms/op", "B/op", "allocs/op"))
	sb.WriteString(strings.Repeat("-", 132) + "\n")

	for _, e := range allMapBenchmarks() {
		res := testing.Benchmark(e.Fn)
		require.Greater(t, res.N, 0, "benchmark %s failed (N=0)", e.Name)
		nsPerOp := res.NsPerOp()
		sb.WriteString(fmt.Sprintf("%-36s | %-30s | %8d | %12d | %10.4f | %10d | %10d\n",
			e.Name, e.Route, res.N, nsPerOp, float64(nsPerOp)/1e6, res.AllocedBytesPerOp(), res.AllocsPerOp()))
	}
	sb.WriteString("====================================================================================================\n")

	require.NoError(t, os.MkdirAll(filepath.Join("reports"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join("reports", "benchmark.txt"), []byte(sb.String()), 0o644))
	t.Log("\n" + sb.String())
}

func BenchmarkAll(b *testing.B) {
	for _, entry := range allMapBenchmarks() {
		b.Run(entry.Name, entry.Fn)
	}
}
