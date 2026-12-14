package sync_handlers_benchmark_test

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type syncBenchEntry struct {
	Name  string
	Route string
	Fn    func(*testing.B)
}

var syncBenchmarks = []syncBenchEntry{
	{Name: "BenchmarkGetDeltasHandler", Route: "POST /sync/deltas", Fn: BenchmarkGetDeltasHandler},
	{Name: "BenchmarkSyncActivityHandler", Route: "POST /sync/activity", Fn: BenchmarkSyncActivityHandler},
	{Name: "BenchmarkSyncIdentityHandler", Route: "POST /sync/identity", Fn: BenchmarkSyncIdentityHandler},
	{Name: "BenchmarkSyncInboxHandler", Route: "POST /sync/inbox", Fn: BenchmarkSyncInboxHandler},
	{Name: "BenchmarkSyncMessagesHandler", Route: "POST /sync/messages", Fn: BenchmarkSyncMessagesHandler},
}

func TestRunAllBenchmarks(t *testing.T) {
	var sb strings.Builder
	sb.WriteString("================================================================================\n")
	sb.WriteString("BENCHMARK REPORT — sync_handlers\n")
	sb.WriteString(fmt.Sprintf("Date: %s\n", time.Now().Format(time.RFC3339)))
	sb.WriteString("================================================================================\n\n")

	for _, e := range syncBenchmarks {
		res := testing.Benchmark(e.Fn)
		require.Greater(t, res.N, 0, "benchmark %s failed (N=0)", e.Name)
		nsPerOp := res.NsPerOp()
		msPerOp := float64(nsPerOp) / 1e6
		sb.WriteString(fmt.Sprintf("%-35s | %-25s | N=%-8d | %10d ns/op | %8.4f ms/op | %8d B/op | %6d allocs/op\n",
			e.Name, e.Route, res.N, nsPerOp, msPerOp, res.AllocedBytesPerOp(), res.AllocsPerOp()))
	}

	reportDir := filepath.Join("reports")
	require.NoError(t, os.MkdirAll(reportDir, 0o755))
	reportPath := filepath.Join(reportDir, "benchmark.txt")
	require.NoError(t, os.WriteFile(reportPath, []byte(sb.String()), 0o644))
}

func BenchmarkAll(b *testing.B) {
	for _, e := range syncBenchmarks {
		b.Run(e.Name, e.Fn)
	}
}
