package auth_handlers_benchmark_test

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

func allAuthBenchmarks() []benchEntry {
	return []benchEntry{
		{Name: "BenchmarkAddCertificationHandler", Route: "POST /certification", Fn: BenchmarkAddCertificationHandler},
		{Name: "BenchmarkDeleteSessionHandler", Route: "DELETE /session/delete", Fn: BenchmarkDeleteSessionHandler},
		{Name: "BenchmarkLoginHandler", Route: "POST /login", Fn: BenchmarkLoginHandler},
		{Name: "BenchmarkLogoutHandler", Route: "POST /logout", Fn: BenchmarkLogoutHandler},
		{Name: "BenchmarkGetSessionsHandler", Route: "GET /session/get", Fn: BenchmarkGetSessionsHandler},
		{Name: "BenchmarkSignUpHandler", Route: "POST /signup", Fn: BenchmarkSignUpHandler},
	}
}

func TestRunAllBenchmarks(t *testing.T) {
	var sb strings.Builder
	sb.WriteString("====================================================================================================\n")
	sb.WriteString("  BENCHMARK REPORT — auth_handlers\n")
	sb.WriteString("====================================================================================================\n")
	sb.WriteString(fmt.Sprintf("%-36s | %-28s | %8s | %12s | %10s | %10s | %10s\n",
		"Benchmark", "Route", "N", "ns/op", "ms/op", "B/op", "allocs/op"))
	sb.WriteString(strings.Repeat("-", 130) + "\n")

	for _, e := range allAuthBenchmarks() {
		res := testing.Benchmark(e.Fn)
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
	for _, entry := range allAuthBenchmarks() {
		b.Run(entry.Name, entry.Fn)
	}
}
