package relation_handlers_benchmark_test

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

func allRelationBenchmarks() []benchEntry {
	return []benchEntry{
		{Name: "BenchmarkBlockHandler", Route: "POST /block/set", Fn: BenchmarkBlockHandler},
		{Name: "BenchmarkUnBlockHandler", Route: "DELETE /block/delete", Fn: BenchmarkUnBlockHandler},
		{Name: "BenchmarkFollowHandler", Route: "POST /follow/set", Fn: BenchmarkFollowHandler},
		{Name: "BenchmarkUnFollowHandler", Route: "DELETE /follow/delete", Fn: BenchmarkUnFollowHandler},
		{Name: "BenchmarkFriendHandler", Route: "POST /friend/set", Fn: BenchmarkFriendHandler},
		{Name: "BenchmarkUnFriendHandler", Route: "DELETE /friend/delete", Fn: BenchmarkUnFriendHandler},
		{Name: "BenchmarkGetBlockedUsersHandler", Route: "POST /block/get", Fn: BenchmarkGetBlockedUsersHandler},
		{Name: "BenchmarkGetFollowersHandler", Route: "POST /follow/get", Fn: BenchmarkGetFollowersHandler},
		{Name: "BenchmarkGetFriendsHandler", Route: "POST /friend/get", Fn: BenchmarkGetFriendsHandler},
	}
}

func TestRunAllBenchmarks(t *testing.T) {
	var sb strings.Builder
	sb.WriteString("====================================================================================================\n")
	sb.WriteString("  BENCHMARK REPORT — relation_handlers\n")
	sb.WriteString("====================================================================================================\n")
	sb.WriteString(fmt.Sprintf("%-36s | %-28s | %8s | %12s | %10s | %10s | %10s\n",
		"Benchmark", "Route", "N", "ns/op", "ms/op", "B/op", "allocs/op"))
	sb.WriteString(strings.Repeat("-", 130) + "\n")

	for _, e := range allRelationBenchmarks() {
		res := testing.Benchmark(e.Fn)
		require.Greater(t, res.N, 0, "benchmark %s failed (N=0)", e.Name)
		nsPerOp := res.NsPerOp()
		sb.WriteString(fmt.Sprintf("%-36s | %-28s | %8d | %12d | %10.4f | %10d | %10d\n",
			e.Name, e.Route, res.N, nsPerOp, float64(nsPerOp)/1e6, res.AllocedBytesPerOp(), res.AllocsPerOp()))
	}
	sb.WriteString("====================================================================================================\n")

	require.NoError(t, os.MkdirAll(filepath.Join("reports"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join("reports", "benchmark.txt"), []byte(sb.String()), 0o644))
	t.Log("\n" + sb.String())
}

func BenchmarkAll(b *testing.B) {
	for _, entry := range allRelationBenchmarks() {
		b.Run(entry.Name, entry.Fn)
	}
}
