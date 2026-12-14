package member_handlers_benchmark_test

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

func allMemberBenchmarks() []benchEntry {
	return []benchEntry{
		{Name: "BenchmarkAcceptCommunityRequestHandler", Route: "POST /conversation/community/members/requests/accept", Fn: BenchmarkAcceptCommunityRequestHandler},
		{Name: "BenchmarkBanMemberHandler", Route: "DELETE /group/user/ban/set", Fn: BenchmarkBanMemberHandler},
		{Name: "BenchmarkDemoteMemberHandler", Route: "DELETE /group/promote/delete", Fn: BenchmarkDemoteMemberHandler},
		{Name: "BenchmarkGetBannedMembersHandler", Route: "POST /group/user/ban/get", Fn: BenchmarkGetBannedMembersHandler},
		{Name: "BenchmarkGetCommunityRequestsHandler", Route: "POST /conversation/community/members/requests/get", Fn: BenchmarkGetCommunityRequestsHandler},
		{Name: "BenchmarkGetConversationMembersHandler", Route: "POST /conversation/members/get", Fn: BenchmarkGetConversationMembersHandler},
		{Name: "BenchmarkGetMutedMembersHandler", Route: "POST /conversations/members/muted", Fn: BenchmarkGetMutedMembersHandler},
		{Name: "BenchmarkMuteMemberHandler", Route: "POST /conversations/members/mute", Fn: BenchmarkMuteMemberHandler},
		{Name: "BenchmarkPromoteMemberHandler", Route: "POST /group/promote/set", Fn: BenchmarkPromoteMemberHandler},
		{Name: "BenchmarkRefuseCommunityRequestHandler", Route: "POST /conversation/community/members/requests/refusal", Fn: BenchmarkRefuseCommunityRequestHandler},
		{Name: "BenchmarkUnbanMembersHandler", Route: "POST /group/user/ban/delete", Fn: BenchmarkUnbanMembersHandler},
		{Name: "BenchmarkUpdateMemberSettingsHandler", Route: "PATCH /conversation/settings", Fn: BenchmarkUpdateMemberSettingsHandler},
	}
}

func TestRunAllBenchmarks(t *testing.T) {
	var sb strings.Builder
	sb.WriteString("====================================================================================================\n")
	sb.WriteString("  BENCHMARK REPORT — member_handlers\n")
	sb.WriteString("====================================================================================================\n")
	sb.WriteString(fmt.Sprintf("%-40s | %-54s | %8s | %12s | %10s | %10s | %10s\n",
		"Benchmark", "Route", "N", "ns/op", "ms/op", "B/op", "allocs/op"))
	sb.WriteString(strings.Repeat("-", 160) + "\n")

	for _, e := range allMemberBenchmarks() {
		res := testing.Benchmark(e.Fn)
		require.Greater(t, res.N, 0, "benchmark %s failed (N=0)", e.Name)
		nsPerOp := res.NsPerOp()
		sb.WriteString(fmt.Sprintf("%-40s | %-54s | %8d | %12d | %10.4f | %10d | %10d\n",
			e.Name, e.Route, res.N, nsPerOp, float64(nsPerOp)/1e6, res.AllocedBytesPerOp(), res.AllocsPerOp()))
	}
	sb.WriteString("====================================================================================================\n")

	require.NoError(t, os.MkdirAll(filepath.Join("reports"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join("reports", "benchmark.txt"), []byte(sb.String()), 0o644))
	t.Log("\n" + sb.String())
}

func BenchmarkAll(b *testing.B) {
	for _, entry := range allMemberBenchmarks() {
		b.Run(entry.Name, entry.Fn)
	}
}
