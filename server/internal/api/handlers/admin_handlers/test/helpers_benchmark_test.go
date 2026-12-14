package admin_handlers_benchmark_test

import (
	"bytes"
	"database/sql/driver"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type benchEntry struct {
	Name  string
	Route string
	Fn    func(*testing.B)
}

func setupMockDBForBench(b *testing.B, onQuery func(string, []driver.NamedValue) (driver.Rows, error), onExec func(string, []driver.NamedValue) (driver.Result, error)) {
	b.Helper()
	_, cleanup := test.SetupMockDB(&testing.T{}, onQuery, onExec)
	b.Cleanup(cleanup)
}

func doBenchJSONRequest(b *testing.B, router *gin.Engine, method, path string, body []byte) int {
	b.Helper()
	var req *http.Request
	if body != nil {
		req = httptest.NewRequest(method, path, bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
	} else {
		req = httptest.NewRequest(method, path, nil)
	}
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code < 200 || w.Code >= 300 {
		b.Fatalf("expected 2xx for %s %s, got %d: %s", method, path, w.Code, w.Body.String())
	}
	return w.Code
}

func runAndWriteBenchmarkReport(t *testing.T, pkgName string, entries []benchEntry) {
	t.Helper()
	var sb strings.Builder
	sb.WriteString("====================================================================================================\n")
	sb.WriteString(fmt.Sprintf("  BENCHMARK REPORT — %s\n", pkgName))
	sb.WriteString("====================================================================================================\n")
	sb.WriteString(fmt.Sprintf("%-42s | %-38s | %8s | %12s | %10s | %10s | %10s\n",
		"Benchmark", "Route", "N", "ns/op", "ms/op", "B/op", "allocs/op"))
	sb.WriteString(strings.Repeat("-", 146) + "\n")

	for _, e := range entries {
		res := testing.Benchmark(e.Fn)
		nsPerOp := res.NsPerOp()
		msPerOp := float64(nsPerOp) / 1e6
		sb.WriteString(fmt.Sprintf("%-42s | %-38s | %8d | %12d | %10.4f | %10d | %10d\n",
			e.Name, e.Route, res.N, nsPerOp, msPerOp, res.AllocedBytesPerOp(), res.AllocsPerOp()))
	}
	sb.WriteString("====================================================================================================\n")

	reportsDir := filepath.Join("reports")
	require.NoError(t, os.MkdirAll(reportsDir, 0o755))
	outPath := filepath.Join(reportsDir, "benchmark.txt")
	require.NoError(t, os.WriteFile(outPath, []byte(sb.String()), 0o644))
	t.Log("\n" + sb.String())
}
