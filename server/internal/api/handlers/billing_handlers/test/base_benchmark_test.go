package billing_handlers_benchmark_test

import "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"

func baseBillingBenchmarks() []test.BaseBenchEntry {
	return []test.BaseBenchEntry{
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
