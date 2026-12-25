package billing_handlers_benchmark_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/billing_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/billing_models"
	"github.com/gin-gonic/gin"
)

var (
	benchInvoicePDF = []byte("%PDF-1.4\n%numan-bench-invoice\n%%EOF\n")
	benchInvoiceSHA = func() string {
		sum := sha256.Sum256(benchInvoicePDF)
		return hex.EncodeToString(sum[:])
	}()
)

type benchBillingFacade struct{}

func (m *benchBillingFacade) GetQuote(_ context.Context, _ int64, ipCountry string, req billing_models.QuoteRequest) (billing_models.QuoteResponse, error) {
	return billing_models.QuoteResponse{PlanCode: req.PlanCode, Currency: req.Currency, GrossAmountMinor: 999, TaxCountryCode: ipCountry}, nil
}
func (m *benchBillingFacade) CreateCheckout(_ context.Context, _ int64, _, _, _, _ string, _ billing_models.CreateCheckoutRequest) (billing_models.CreateCheckoutResponse, error) {
	return billing_models.CreateCheckoutResponse{CheckoutID: 101, Provider: billing_models.ProviderGoCardless, RedirectURL: "https://pay.gocardless.com/flow/bench", ExpiresAtMs: 1800000000000}, nil
}
func (m *benchBillingFacade) GetEntitlement(_ context.Context, userID int64) (billing_models.EntitlementView, error) {
	return billing_models.EntitlementView{UserID: userID, Tier: billing_models.TierPlus, Status: billing_models.SubStatusActive, CacheVersion: 2}, nil
}
func (m *benchBillingFacade) GetSubscription(_ context.Context, userID int64) (billing_models.SubscriptionRecord, error) {
	uid := userID
	return billing_models.SubscriptionRecord{ID: 77, UserID: &uid, Tier: billing_models.TierPlus, Status: billing_models.SubStatusActive}, nil
}
func (m *benchBillingFacade) CancelSubscription(_ context.Context, _ int64, _ string, req billing_models.CancelSubscriptionRequest) (billing_models.CancelSubscriptionResponse, error) {
	return billing_models.CancelSubscriptionResponse{SubscriptionID: req.SubscriptionID, Status: billing_models.SubStatusCancelledAtPeriodEnd, CancelAtPeriodEnd: !req.Immediate}, nil
}
func (m *benchBillingFacade) ListInvoices(_ context.Context, _ int64, _ billing_models.ListInvoicesRequest) ([]billing_models.InvoiceRecord, error) {
	return []billing_models.InvoiceRecord{{ID: 501, InvoiceNumber: "FAC-2026-000001", Currency: billing_models.CurrencyEUR, GrossAmountMinor: 999}}, nil
}
func (m *benchBillingFacade) DownloadInvoicePDF(_ context.Context, _ int64, invoiceID int64) (billing_models.InvoiceRecord, []byte, error) {
	return billing_models.InvoiceRecord{ID: invoiceID, InvoiceNumber: "FAC-2026-000001", PDFSHA256: benchInvoiceSHA}, benchInvoicePDF, nil
}
func (m *benchBillingFacade) AdminExportOSS(_ context.Context, req billing_models.AdminExportRequest) (billing_models.AdminExportResponse, error) {
	return billing_models.AdminExportResponse{ExportType: "oss", Year: req.Year, Quarter: req.Quarter, RowCount: 1}, nil
}
func (m *benchBillingFacade) AdminExportEReporting(_ context.Context, req billing_models.AdminExportRequest) (billing_models.AdminExportResponse, error) {
	return billing_models.AdminExportResponse{ExportType: "ereporting", Year: req.Year, Quarter: req.Quarter, RowCount: 2}, nil
}
func (m *benchBillingFacade) AdminRefundPayment(_ context.Context, _ int64, _ billing_models.AdminRefundRequest) (billing_models.RefundResult, error) {
	return billing_models.RefundResult{Version: billing_models.ContractVersionV1, Provider: billing_models.ProviderMollie, ExternalRefundRef: "re_123", Status: "refunded"}, nil
}
func (m *benchBillingFacade) AdminUpsertVATRate(_ context.Context, req billing_models.AdminUpsertVATRateRequest) (billing_models.VATRateRecord, error) {
	return billing_models.VATRateRecord{CountryCode: req.CountryCode, RateBps: req.RateBps}, nil
}

func setupBillingBenchRouter(b *testing.B) *gin.Engine {
	b.Helper()
	gin.SetMode(gin.TestMode)
	billing_handlers.SetBillingFacade(&benchBillingFacade{})
	b.Cleanup(func() { billing_handlers.SetBillingFacade(nil) })

	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("userID", int64(1001))
		c.Next()
	})
	r.POST("/billing/quote", billing_handlers.QuoteHandler)
	r.POST("/billing/checkout", billing_handlers.CreateCheckoutHandler)
	r.GET("/billing/entitlement", billing_handlers.GetEntitlementHandler)
	r.GET("/billing/subscription", billing_handlers.GetSubscriptionHandler)
	r.POST("/billing/subscription/cancel", billing_handlers.CancelSubscriptionHandler)
	r.POST("/billing/invoices/list", billing_handlers.ListInvoicesHandler)
	r.POST("/billing/invoices/download", billing_handlers.DownloadInvoiceHandler)
	r.POST("/admin/billing/exports/oss", billing_handlers.AdminOSSExportHandler)
	r.POST("/admin/billing/exports/ereporting", billing_handlers.AdminEReportingExportHandler)
	r.POST("/admin/billing/refund", billing_handlers.AdminRefundHandler)
	r.POST("/admin/billing/vat-rates/set", billing_handlers.AdminUpsertVATRateHandler)
	return r
}

func runBillingBench(b *testing.B, r *gin.Engine, method, path string, payload []byte) {
	b.Helper()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		var req *http.Request
		if payload != nil {
			req = httptest.NewRequest(method, path, bytes.NewReader(payload))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Idempotency-Key", "bench-idem-key-0001")
			req.Header.Set("X-GeoIP-Country", "FR")
		} else {
			req = httptest.NewRequest(method, path, nil)
		}
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code < 200 || w.Code >= 300 {
			b.Fatalf("expected 2xx for %s %s, got %d: %s", method, path, w.Code, w.Body.String())
		}
	}
}

func BenchmarkQuoteHandler(b *testing.B) {
	runBillingBench(b, setupBillingBenchRouter(b), http.MethodPost, "/billing/quote", []byte(`{"plan_code":"plus_monthly","currency":"EUR","country_code":"FR"}`))
}
func BenchmarkCreateCheckoutHandler(b *testing.B) {
	payload := `{"plan_code":"plus_monthly","currency":"EUR","success_url":"https://numan.app/billing/success","cancel_url":"https://numan.app/billing/cancel","consent":{"terms_version":"2026-01","terms_accepted":true,"auto_renewal_accepted":true,"withdrawal_waiver_accepted":true,"waiver_text_hash":"` + strings.Repeat("a", 64) + `"}}`
	runBillingBench(b, setupBillingBenchRouter(b), http.MethodPost, "/billing/checkout", []byte(payload))
}
func BenchmarkGetEntitlementHandler(b *testing.B) {
	runBillingBench(b, setupBillingBenchRouter(b), http.MethodGet, "/billing/entitlement", nil)
}
func BenchmarkGetSubscriptionHandler(b *testing.B) {
	runBillingBench(b, setupBillingBenchRouter(b), http.MethodGet, "/billing/subscription", nil)
}
func BenchmarkCancelSubscriptionHandler(b *testing.B) {
	runBillingBench(b, setupBillingBenchRouter(b), http.MethodPost, "/billing/subscription/cancel", []byte(`{"subscription_id":77,"immediate":false}`))
}
func BenchmarkListInvoicesHandler(b *testing.B) {
	runBillingBench(b, setupBillingBenchRouter(b), http.MethodPost, "/billing/invoices/list", []byte(`{"limit":20,"offset":0}`))
}
func BenchmarkDownloadInvoiceHandler(b *testing.B) {
	runBillingBench(b, setupBillingBenchRouter(b), http.MethodPost, "/billing/invoices/download", []byte(`{"invoice_id":501}`))
}
func BenchmarkAdminOSSExportHandler(b *testing.B) {
	runBillingBench(b, setupBillingBenchRouter(b), http.MethodPost, "/admin/billing/exports/oss", []byte(`{"year":2026,"quarter":1}`))
}
func BenchmarkAdminEReportingExportHandler(b *testing.B) {
	runBillingBench(b, setupBillingBenchRouter(b), http.MethodPost, "/admin/billing/exports/ereporting", []byte(`{"year":2026,"quarter":1}`))
}
func BenchmarkAdminRefundHandler(b *testing.B) {
	runBillingBench(b, setupBillingBenchRouter(b), http.MethodPost, "/admin/billing/refund", []byte(`{"payment_id":9001,"amount_minor":999,"reason":"customer_request"}`))
}
func BenchmarkAdminUpsertVATRateHandler(b *testing.B) {
	runBillingBench(b, setupBillingBenchRouter(b), http.MethodPost, "/admin/billing/vat-rates/set", []byte(`{"country_code":"FR","rate_bps":2000,"rate_type":"standard","effective_from_ms":1700000000000,"legislation_ref":"CGI art. 278"}`))
}
