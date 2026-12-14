package two_factor_handlers_benchmark_test

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type twoFactorBenchEntry struct {
	Name  string
	Route string
	Fn    func(*testing.B)
}

var twoFactorBenchmarks = []twoFactorBenchEntry{
	{Name: "BenchmarkConfirmTwoFactorSetupHandler", Route: "POST /auth/2fa/confirm", Fn: BenchmarkConfirmTwoFactorSetupHandler},
	{Name: "BenchmarkDeletePasskeyHandler", Route: "DELETE /auth/passkeys", Fn: BenchmarkDeletePasskeyHandler},
	{Name: "BenchmarkDisableTwoFactorHandler", Route: "POST /auth/2fa/disable", Fn: BenchmarkDisableTwoFactorHandler},
	{Name: "BenchmarkGetPasskeysHandler", Route: "GET /auth/passkeys", Fn: BenchmarkGetPasskeysHandler},
	{Name: "BenchmarkSendTwoFactorEmailCodeHandler", Route: "POST /verify-2fa/email/send", Fn: BenchmarkSendTwoFactorEmailCodeHandler},
	{Name: "BenchmarkSetupTwoFactorHandler", Route: "POST /auth/2fa/setup", Fn: BenchmarkSetupTwoFactorHandler},
	{Name: "BenchmarkVerifyTwoFactorTOTPHandler", Route: "POST /verify-2fa/totp", Fn: BenchmarkVerifyTwoFactorTOTPHandler},
	{Name: "BenchmarkVerifyTwoFactorEmailHandler", Route: "POST /verify-2fa/email", Fn: BenchmarkVerifyTwoFactorEmailHandler},
	{Name: "BenchmarkVerifyTwoFactorPasskeyHandler", Route: "POST /verify-2fa/passkey", Fn: BenchmarkVerifyTwoFactorPasskeyHandler},
}

func TestRunAllBenchmarks(t *testing.T) {
	var sb strings.Builder
	sb.WriteString("================================================================================\n")
	sb.WriteString("BENCHMARK REPORT — two_factor_handlers\n")
	sb.WriteString(fmt.Sprintf("Date: %s\n", time.Now().Format(time.RFC3339)))
	sb.WriteString("================================================================================\n\n")

	for _, e := range twoFactorBenchmarks {
		res := testing.Benchmark(e.Fn)
		require.Greater(t, res.N, 0, "benchmark %s failed (N=0)", e.Name)
		nsPerOp := res.NsPerOp()
		msPerOp := float64(nsPerOp) / 1e6
		sb.WriteString(fmt.Sprintf("%-40s | %-28s | N=%-8d | %10d ns/op | %8.4f ms/op | %8d B/op | %6d allocs/op\n",
			e.Name, e.Route, res.N, nsPerOp, msPerOp, res.AllocedBytesPerOp(), res.AllocsPerOp()))
	}

	reportDir := filepath.Join("reports")
	require.NoError(t, os.MkdirAll(reportDir, 0o755))
	reportPath := filepath.Join(reportDir, "benchmark.txt")
	require.NoError(t, os.WriteFile(reportPath, []byte(sb.String()), 0o644))
}

func BenchmarkAll(b *testing.B) {
	for _, e := range twoFactorBenchmarks {
		b.Run(e.Name, e.Fn)
	}
}
