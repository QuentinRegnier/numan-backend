package community_recommendation_handlers_benchmark_test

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

func allCommunityRecoBenchmarks() []benchEntry {
	return []benchEntry{
		{Name: "BenchmarkGetCommunityRecommendationsHandler", Route: "POST /communities/recommendations", Fn: BenchmarkGetCommunityRecommendationsHandler},
		{Name: "BenchmarkPinCommunityHandler", Route: "POST /admin/communities/pin", Fn: BenchmarkPinCommunityHandler},
		{Name: "BenchmarkSetPartnerHandler", Route: "POST /admin/communities/partner", Fn: BenchmarkSetPartnerHandler},
		{Name: "BenchmarkUnpinCommunityHandler", Route: "POST /admin/communities/unpin", Fn: BenchmarkUnpinCommunityHandler},
	}
}

func TestRunAllBenchmarks(t *testing.T) {
	var sb strings.Builder
	sb.WriteString("====================================================================================================\n")
	sb.WriteString("  BENCHMARK REPORT — community_recommendation_handlers\n")
	sb.WriteString("====================================================================================================\n")
	sb.WriteString(fmt.Sprintf("%-45s | %-34s | %8s | %12s | %10s | %10s | %10s\n",
		"Benchmark", "Route", "N", "ns/op", "ms/op", "B/op", "allocs/op"))
	sb.WriteString(strings.Repeat("-", 145) + "\n")

	for _, e := range allCommunityRecoBenchmarks() {
		res := testing.Benchmark(e.Fn)
		require.Greater(t, res.N, 0, "benchmark %s failed (N=0)", e.Name)
		nsPerOp := res.NsPerOp()
		sb.WriteString(fmt.Sprintf("%-45s | %-34s | %8d | %12d | %10.4f | %10d | %10d\n",
			e.Name, e.Route, res.N, nsPerOp, float64(nsPerOp)/1e6, res.AllocedBytesPerOp(), res.AllocsPerOp()))
	}
	sb.WriteString("====================================================================================================\n")

	require.NoError(t, os.MkdirAll(filepath.Join("reports"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join("reports", "benchmark.txt"), []byte(sb.String()), 0o644))
	t.Log("\n" + sb.String())
}

func BenchmarkAll(b *testing.B) {
	for _, entry := range allCommunityRecoBenchmarks() {
		b.Run(entry.Name, entry.Fn)
	}
}
