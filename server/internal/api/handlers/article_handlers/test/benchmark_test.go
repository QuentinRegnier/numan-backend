package article_handlers_benchmark_test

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

func allArticleBenchmarks() []benchEntry {
	return []benchEntry{
		{Name: "BenchmarkGetArticleHandler", Route: "POST /articles/get", Fn: BenchmarkGetArticleHandler},
		{Name: "BenchmarkListArticlesHandler", Route: "POST /articles/list", Fn: BenchmarkListArticlesHandler},
	}
}

func TestRunAllBenchmarks(t *testing.T) {
	var sb strings.Builder
	sb.WriteString("====================================================================================================\n")
	sb.WriteString("  BENCHMARK REPORT — article_handlers\n")
	sb.WriteString("====================================================================================================\n")
	sb.WriteString(fmt.Sprintf("%-36s | %-28s | %8s | %12s | %10s | %10s | %10s\n",
		"Benchmark", "Route", "N", "ns/op", "ms/op", "B/op", "allocs/op"))
	sb.WriteString(strings.Repeat("-", 130) + "\n")

	for _, e := range allArticleBenchmarks() {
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
	for _, entry := range allArticleBenchmarks() {
		b.Run(entry.Name, entry.Fn)
	}
}
