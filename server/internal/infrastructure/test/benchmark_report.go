package test

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

var applyBenchTimeOnce sync.Once

func applyBenchTimeFromEnv() {
	applyBenchTimeOnce.Do(func() {
		v := strings.TrimSpace(os.Getenv("NUMAN_BENCH_TIME"))
		if v == "" {
			return
		}
		if f := flag.Lookup("test.benchtime"); f != nil {
			_ = f.Value.Set(v)
		}
	})
}

// StressBenchMode constants represent the three sequential fallback/hydration modes
// executed by every stress benchmark suite.
const (
	StressModeRedis    = "redis"
	StressModeMongo    = "mongo"
	StressModePostgres = "postgres"
)

// BaseBenchEntry describes an algorithmic / minimal-dataset handler benchmark.
type BaseBenchEntry struct {
	Name  string
	Route string
	Fn    func(*testing.B)
}

// StressBenchEntry describes a realistic-volume stress benchmark executed for a specific storage tier mode.
type StressBenchEntry struct {
	Name   string
	Route  string
	Mode   string
	Volume string
	Fn     func(*testing.B)
}

// WriteBaseBenchmarkReport executes all base benchmarks and writes reports/base_benchmark.txt.
func WriteBaseBenchmarkReport(t *testing.T, pkgName string, entries []BaseBenchEntry) {
	t.Helper()
	var sb strings.Builder
	sb.WriteString("====================================================================================================\n")
	sb.WriteString(fmt.Sprintf("  BASE BENCHMARK REPORT — %s\n", pkgName))
	sb.WriteString(fmt.Sprintf("  Date: %s\n", time.Now().Format(time.RFC3339)))
	sb.WriteString("====================================================================================================\n")
	sb.WriteString(fmt.Sprintf("%-42s | %-30s | %8s | %12s | %10s | %10s | %10s\n",
		"Benchmark", "Route", "N", "ns/op", "ms/op", "B/op", "allocs/op"))
	sb.WriteString(strings.Repeat("-", 138) + "\n")

	applyBenchTimeFromEnv()
	for _, e := range entries {
		res := testing.Benchmark(e.Fn)
		require.Greater(t, res.N, 0, "base benchmark %s failed (N=0)", e.Name)
		nsPerOp := res.NsPerOp()
		sb.WriteString(fmt.Sprintf("%-42s | %-30s | %8d | %12d | %10.4f | %10d | %10d\n",
			e.Name, e.Route, res.N, nsPerOp, float64(nsPerOp)/1e6, res.AllocedBytesPerOp(), res.AllocsPerOp()))
	}
	sb.WriteString("====================================================================================================\n")

	require.NoError(t, os.MkdirAll("reports", 0o755))
	require.NoError(t, os.WriteFile(filepath.Join("reports", "base_benchmark.txt"), []byte(sb.String()), 0o644))
	t.Log("\n" + sb.String())
}

// WriteStressBenchmarkReport executes all stress benchmarks (redis, mongo, postgres)
// and writes reports/stress_benchmark.txt.
func WriteStressBenchmarkReport(t *testing.T, pkgName string, entries []StressBenchEntry) {
	t.Helper()
	var sb strings.Builder
	sb.WriteString("========================================================================================================================\n")
	sb.WriteString(fmt.Sprintf("  STRESS BENCHMARK REPORT — %s (modes: redis, mongo, postgres)\n", pkgName))
	sb.WriteString(fmt.Sprintf("  Date: %s\n", time.Now().Format(time.RFC3339)))
	sb.WriteString("========================================================================================================================\n")
	sb.WriteString(fmt.Sprintf("%-44s | %-28s | %-8s | %-12s | %8s | %12s | %10s | %10s | %10s\n",
		"Benchmark", "Route", "Mode", "Volume", "N", "ns/op", "ms/op", "B/op", "allocs/op"))
	sb.WriteString(strings.Repeat("-", 164) + "\n")

	applyBenchTimeFromEnv()
	for _, e := range entries {
		res := testing.Benchmark(e.Fn)
		require.Greater(t, res.N, 0, "stress benchmark %s (%s) failed (N=0)", e.Name, e.Mode)
		nsPerOp := res.NsPerOp()
		sb.WriteString(fmt.Sprintf("%-44s | %-28s | %-8s | %-12s | %8d | %12d | %10.4f | %10d | %10d\n",
			e.Name, e.Route, e.Mode, e.Volume, res.N, nsPerOp, float64(nsPerOp)/1e6, res.AllocedBytesPerOp(), res.AllocsPerOp()))
	}
	sb.WriteString("========================================================================================================================\n")

	require.NoError(t, os.MkdirAll("reports", 0o755))
	require.NoError(t, os.WriteFile(filepath.Join("reports", "stress_benchmark.txt"), []byte(sb.String()), 0o644))
	t.Log("\n" + sb.String())
}
