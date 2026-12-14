package conversation_handlers_benchmark_test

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

func allConversationBenchmarks() []benchEntry {
	return []benchEntry{
		{Name: "BenchmarkAddMemberHandler", Route: "POST /group/user/set", Fn: BenchmarkAddMemberHandler},
		{Name: "BenchmarkCreateCommunityHandler", Route: "POST /conversation/community/set", Fn: BenchmarkCreateCommunityHandler},
		{Name: "BenchmarkCreateConversationHandler", Route: "POST /conversation/set", Fn: BenchmarkCreateConversationHandler},
		{Name: "BenchmarkGetConversationsHandler", Route: "POST /conversation/get", Fn: BenchmarkGetConversationsHandler},
		{Name: "BenchmarkGetUserConversationsHandler", Route: "POST /conversation/user/get", Fn: BenchmarkGetUserConversationsHandler},
		{Name: "BenchmarkGetWatermarksHandler", Route: "POST /conversation/watermarks/get", Fn: BenchmarkGetWatermarksHandler},
		{Name: "BenchmarkJoinGroupHandler", Route: "POST /group/join", Fn: BenchmarkJoinGroupHandler},
		{Name: "BenchmarkLeaveConversationHandler", Route: "DELETE /conversation/delete", Fn: BenchmarkLeaveConversationHandler},
		{Name: "BenchmarkPinConversationHandler", Route: "POST /conversation/pin", Fn: BenchmarkPinConversationHandler},
		{Name: "BenchmarkSuggestContactsHandler", Route: "POST /conversation/suggest", Fn: BenchmarkSuggestContactsHandler},
		{Name: "BenchmarkUnpinConversationHandler", Route: "DELETE /conversation/unpin", Fn: BenchmarkUnpinConversationHandler},
		{Name: "BenchmarkUpdateConversationHandler", Route: "PUT /conversation/update", Fn: BenchmarkUpdateConversationHandler},
	}
}

func TestRunAllBenchmarks(t *testing.T) {
	var sb strings.Builder
	sb.WriteString("====================================================================================================\n")
	sb.WriteString("  BENCHMARK REPORT — conversation_handlers\n")
	sb.WriteString("====================================================================================================\n")
	sb.WriteString(fmt.Sprintf("%-38s | %-34s | %8s | %12s | %10s | %10s | %10s\n",
		"Benchmark", "Route", "N", "ns/op", "ms/op", "B/op", "allocs/op"))
	sb.WriteString(strings.Repeat("-", 138) + "\n")

	for _, e := range allConversationBenchmarks() {
		res := testing.Benchmark(e.Fn)
		require.Greater(t, res.N, 0, "benchmark %s failed (N=0)", e.Name)
		nsPerOp := res.NsPerOp()
		sb.WriteString(fmt.Sprintf("%-38s | %-34s | %8d | %12d | %10.4f | %10d | %10d\n",
			e.Name, e.Route, res.N, nsPerOp, float64(nsPerOp)/1e6, res.AllocedBytesPerOp(), res.AllocsPerOp()))
	}
	sb.WriteString("====================================================================================================\n")

	require.NoError(t, os.MkdirAll(filepath.Join("reports"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join("reports", "benchmark.txt"), []byte(sb.String()), 0o644))
	t.Log("\n" + sb.String())
}

func BenchmarkAll(b *testing.B) {
	for _, entry := range allConversationBenchmarks() {
		b.Run(entry.Name, entry.Fn)
	}
}
