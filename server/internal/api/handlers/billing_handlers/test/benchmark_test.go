package billing_handlers_benchmark_test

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

func allBillingBenchmarks() []benchEntry {
	return []benchEntry{
		{Name: "BenchmarkQuoteHandler", Route: "POST /billing/quote", Fn: BenchmarkQuoteHandler},
		{Name: "BenchmarkCreateCheckoutHandler", Route: "POST /billing/checkout", Fn: BenchmarkCreateCheckoutHandler},
		{Name: "BenchmarkGetEntitlementHandler", Route: "GET /billing/entitlement", Fn: BenchmarkGetEntitlementHandler},
		{Name: "BenchmarkGetSubscriptionHandler", Route: "GET /billing/subscription", Fn: BenchmarkGetSubscriptionHandler},
		{Name: "BenchmarkCancelSubscriptionHandler", Route: "POST /billing/subscription/cancel", Fn: BenchmarkCancelSubscriptionHandler},
		{Name: "BenchmarkListInvoicesHandler", Route: "POST /billing/invoices/list", Fn: BenchmarkListInvoicesHandler},
		{Name: "BenchmarkDownloadInvoiceHandler", Route: "POST /billing/invoices/download", Fn: BenchmarkDownloadInvoiceHandler},
		{Name: "BenchmarkAdminOSSExportHandler", Route: "POST /admin/billing/exports/oss", Fn: BenchmarkAdminOSSExportHandler},
		{Name: "BenchmarkAdminEReportingExportHandler", Route: "POST /admin/billing/exports/ereporting", Fn: BenchmarkAdminEReportingExportHandler},
		{Name: "BenchmarkAdminRefundHandler", Route: "POST /admin/billing/refund", Fn: BenchmarkAdminRefundHandler},
		{Name: "BenchmarkAdminUpsertVATRateHandler", Route: "POST /admin/billing/vat-rates/set", Fn: BenchmarkAdminUpsertVATRateHandler},
		{Name: "BenchmarkListPublicPricesHandler", Route: "POST /billing/prices/list", Fn: BenchmarkListPublicPricesHandler},
		{Name: "BenchmarkListPublicProductsHandler", Route: "POST /billing/products/list", Fn: BenchmarkListPublicProductsHandler},
		{Name: "BenchmarkListPaymentsHandler", Route: "POST /billing/payments/list", Fn: BenchmarkListPaymentsHandler},
		{Name: "BenchmarkListUserOrdersHandler", Route: "POST /billing/orders/list", Fn: BenchmarkListUserOrdersHandler},
		{Name: "BenchmarkDownloadCreditNoteHandler", Route: "POST /billing/credit-notes/download", Fn: BenchmarkDownloadCreditNoteHandler},
		{Name: "BenchmarkAdminUpsertProductHandler", Route: "POST /admin/billing/products/set", Fn: BenchmarkAdminUpsertProductHandler},
		{Name: "BenchmarkAdminListProductsHandler", Route: "POST /admin/billing/products/list", Fn: BenchmarkAdminListProductsHandler},
		{Name: "BenchmarkAdminListOrdersHandler", Route: "POST /admin/billing/orders/list", Fn: BenchmarkAdminListOrdersHandler},
		{Name: "BenchmarkAdminCreatePriceHandler", Route: "POST /admin/billing/prices/create", Fn: BenchmarkAdminCreatePriceHandler},
		{Name: "BenchmarkAdminGetPriceHandler", Route: "POST /admin/billing/prices/get", Fn: BenchmarkAdminGetPriceHandler},
		{Name: "BenchmarkAdminUpdatePriceHandler", Route: "PUT /admin/billing/prices/update", Fn: BenchmarkAdminUpdatePriceHandler},
		{Name: "BenchmarkAdminDeactivatePriceHandler", Route: "POST /admin/billing/prices/deactivate", Fn: BenchmarkAdminDeactivatePriceHandler},
		{Name: "BenchmarkAdminListPricesHandler", Route: "POST /admin/billing/prices/list", Fn: BenchmarkAdminListPricesHandler},
	}
}

func TestRunAllBenchmarks(t *testing.T) {
	var sb strings.Builder
	sb.WriteString("====================================================================================================\n")
	sb.WriteString("  BENCHMARK REPORT — billing_handlers\n")
	sb.WriteString("====================================================================================================\n")
	sb.WriteString(fmt.Sprintf("%-40s | %-38s | %8s | %12s | %10s | %10s | %10s\n",
		"Benchmark", "Route", "N", "ns/op", "ms/op", "B/op", "allocs/op"))
	sb.WriteString(strings.Repeat("-", 144) + "\n")

	for _, e := range allBillingBenchmarks() {
		res := testing.Benchmark(e.Fn)
		require.Greater(t, res.N, 0, "benchmark %s failed (N=0)", e.Name)
		nsPerOp := res.NsPerOp()
		sb.WriteString(fmt.Sprintf("%-40s | %-38s | %8d | %12d | %10.4f | %10d | %10d\n",
			e.Name, e.Route, res.N, nsPerOp, float64(nsPerOp)/1e6, res.AllocedBytesPerOp(), res.AllocsPerOp()))
	}
	sb.WriteString("====================================================================================================\n")

	require.NoError(t, os.MkdirAll(filepath.Join("reports"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join("reports", "benchmark.txt"), []byte(sb.String()), 0o644))
	t.Log("\n" + sb.String())
}

func BenchmarkAll(b *testing.B) {
	for _, entry := range allBillingBenchmarks() {
		b.Run(entry.Name, entry.Fn)
	}
}
