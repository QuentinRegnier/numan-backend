package billing_handlers_benchmark_test

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/billing_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/billing_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/bson"
)

const stressBillingVolume = 100

type stressBillingFacade struct {
	invoices []billing_models.InvoiceRecord
	mode     string
}

func (m *stressBillingFacade) GetQuote(_ context.Context, _ int64, ipCountry string, req billing_models.QuoteRequest) (billing_models.QuoteResponse, error) {
	return billing_models.QuoteResponse{PlanCode: req.PlanCode, Currency: req.Currency, GrossAmountMinor: 999, TaxCountryCode: ipCountry}, nil
}
func (m *stressBillingFacade) CreateCheckout(_ context.Context, _ int64, _, _, _, _ string, _ billing_models.CreateCheckoutRequest) (billing_models.CreateCheckoutResponse, error) {
	return billing_models.CreateCheckoutResponse{CheckoutID: 101, Provider: billing_models.ProviderGoCardless, RedirectURL: "https://pay.gocardless.com/flow/stress", ExpiresAtMs: 1800000000000}, nil
}
func (m *stressBillingFacade) GetEntitlement(_ context.Context, userID int64) (billing_models.EntitlementView, error) {
	return billing_models.EntitlementView{UserID: userID, Tier: billing_models.TierPlus, Status: billing_models.SubStatusActive, CacheVersion: 2}, nil
}
func (m *stressBillingFacade) GetSubscription(_ context.Context, userID int64) (billing_models.SubscriptionRecord, error) {
	uid := userID
	return billing_models.SubscriptionRecord{ID: 77, UserID: &uid, Tier: billing_models.TierPlus, Status: billing_models.SubStatusActive}, nil
}
func (m *stressBillingFacade) CancelSubscription(_ context.Context, _ int64, _ string, req billing_models.CancelSubscriptionRequest) (billing_models.CancelSubscriptionResponse, error) {
	return billing_models.CancelSubscriptionResponse{SubscriptionID: req.SubscriptionID, Status: billing_models.SubStatusCancelledAtPeriodEnd, CancelAtPeriodEnd: !req.Immediate}, nil
}
func (m *stressBillingFacade) ListInvoices(_ context.Context, _ int64, _ billing_models.ListInvoicesRequest) ([]billing_models.InvoiceRecord, error) {
	return m.invoices, nil
}
func (m *stressBillingFacade) DownloadInvoicePDF(_ context.Context, _ int64, invoiceID int64) (billing_models.InvoiceRecord, []byte, error) {
	return billing_models.InvoiceRecord{ID: invoiceID, InvoiceNumber: "FAC-2026-000001", PDFSHA256: benchInvoiceSHA}, benchInvoicePDF, nil
}
func (m *stressBillingFacade) AdminExportOSS(_ context.Context, req billing_models.AdminExportRequest) (billing_models.AdminExportResponse, error) {
	return billing_models.AdminExportResponse{ExportType: "oss", Year: req.Year, Quarter: req.Quarter, RowCount: len(m.invoices)}, nil
}
func (m *stressBillingFacade) AdminExportEReporting(_ context.Context, req billing_models.AdminExportRequest) (billing_models.AdminExportResponse, error) {
	return billing_models.AdminExportResponse{ExportType: "ereporting", Year: req.Year, Quarter: req.Quarter, RowCount: len(m.invoices)}, nil
}
func (m *stressBillingFacade) AdminRefundPayment(_ context.Context, _ int64, _ billing_models.AdminRefundRequest) (billing_models.RefundResult, error) {
	return billing_models.RefundResult{Version: billing_models.ContractVersionV1, Provider: billing_models.ProviderMollie, ExternalRefundRef: "re_stress_123", Status: "refunded"}, nil
}
func (m *stressBillingFacade) AdminUpsertVATRate(_ context.Context, req billing_models.AdminUpsertVATRateRequest) (billing_models.VATRateRecord, error) {
	return billing_models.VATRateRecord{CountryCode: req.CountryCode, RateBps: req.RateBps}, nil
}

type stressCommerceFacade struct {
	products []billing_models.ProductRecord
	orders   []billing_models.OrderRecord
	payments []billing_models.UserPaymentHistoryItem
}

func (m *stressCommerceFacade) ListPublicPrices(_ context.Context, _ billing_models.ListPublicPricesRequest) (billing_models.ListPublicPricesResponse, error) {
	return billing_models.ListPublicPricesResponse{Currency: billing_models.CurrencyEUR}, nil
}
func (m *stressCommerceFacade) ListUserPayments(_ context.Context, _ int64, req billing_models.ListPaymentsRequest) (billing_models.ListPaymentsResponse, error) {
	return billing_models.ListPaymentsResponse{Payments: m.payments, Limit: req.Limit, Offset: req.Offset}, nil
}
func (m *stressCommerceFacade) DownloadUserCreditNotePDF(_ context.Context, _, _ int64) ([]byte, string, error) {
	return benchCreditNotePDF, "AVO-2026-000001.pdf", nil
}
func (m *stressCommerceFacade) AdminUpsertProduct(_ context.Context, _ int64, req billing_models.AdminUpsertProductRequest) (billing_models.ProductRecord, error) {
	return billing_models.ProductRecord{ID: benchProductUUID, SKU: req.SKU, Kind: req.Kind, Name: req.Name, Active: true}, nil
}
func (m *stressCommerceFacade) ListProducts(_ context.Context, _ billing_models.ListProductsRequest, _ bool) (billing_models.ListProductsResponse, error) {
	return billing_models.ListProductsResponse{Products: m.products}, nil
}
func (m *stressCommerceFacade) ListUserOrders(_ context.Context, _ int64, _ billing_models.ListOrdersRequest) (billing_models.ListOrdersResponse, error) {
	return billing_models.ListOrdersResponse{Orders: m.orders}, nil
}
func (m *stressCommerceFacade) ListAdminOrders(_ context.Context, _ int64, _ billing_models.ListOrdersRequest) (billing_models.ListOrdersResponse, error) {
	return billing_models.ListOrdersResponse{Orders: m.orders}, nil
}

type stressPriceCatalogFacade struct {
	prices []billing_models.PriceRecord
}

func (m *stressPriceCatalogFacade) AdminCreatePrice(_ context.Context, actorID int64, req billing_models.AdminCreatePriceRequest) (billing_models.PriceRecord, error) {
	return billing_models.PriceRecord{ID: benchPriceUUID, Name: req.Name, PriceType: req.PriceType, Active: true, AmountEURMinor: req.AmountEURMinor, Version: 1, CreatedByUserID: actorID}, nil
}
func (m *stressPriceCatalogFacade) AdminGetPrice(_ context.Context, _ int64, req billing_models.AdminGetPriceRequest) (billing_models.AdminPriceResponse, error) {
	return billing_models.AdminPriceResponse{Price: billing_models.PriceRecord{ID: req.PriceID, Active: true, AmountEURMinor: 999, Version: 1}}, nil
}
func (m *stressPriceCatalogFacade) AdminUpdatePrice(_ context.Context, actorID int64, req billing_models.AdminUpdatePriceRequest) (billing_models.PriceRecord, error) {
	return billing_models.PriceRecord{ID: req.PriceID, Name: req.Name, Version: req.ExpectedVersion + 1, UpdatedByUserID: actorID}, nil
}
func (m *stressPriceCatalogFacade) AdminDeactivatePrice(_ context.Context, actorID int64, req billing_models.AdminDeactivatePriceRequest) (billing_models.PriceRecord, error) {
	return billing_models.PriceRecord{ID: req.PriceID, Active: false, Version: 2, UpdatedByUserID: actorID}, nil
}
func (m *stressPriceCatalogFacade) AdminListPrices(_ context.Context, _ int64, _ billing_models.AdminListPricesRequest) (billing_models.AdminListPricesResponse, error) {
	return billing_models.AdminListPricesResponse{Prices: m.prices, Count: len(m.prices)}, nil
}

func buildStressInvoices(count int) []billing_models.InvoiceRecord {
	out := make([]billing_models.InvoiceRecord, 0, count)
	for i := 0; i < count; i++ {
		out = append(out, billing_models.InvoiceRecord{
			ID:               int64(500 + i),
			InvoiceNumber:    fmt.Sprintf("FAC-2026-%06d", i+1),
			Currency:         billing_models.CurrencyEUR,
			GrossAmountMinor: 999,
		})
	}
	return out
}

func buildStressCommerceData(count int, userID int64) ([]billing_models.ProductRecord, []billing_models.OrderRecord, []billing_models.UserPaymentHistoryItem) {
	products := make([]billing_models.ProductRecord, 0, count)
	orders := make([]billing_models.OrderRecord, 0, count)
	payments := make([]billing_models.UserPaymentHistoryItem, 0, count)
	for i := 0; i < count; i++ {
		uid := userID
		products = append(products, billing_models.ProductRecord{
			ID:     fmt.Sprintf("00000000-0000-0000-0000-%012d", i+1),
			SKU:    fmt.Sprintf("sku_stress_%d", i+1),
			Kind:   "subscription",
			Name:   fmt.Sprintf("Numan Plan #%d", i+1),
			Active: true,
		})
		orders = append(orders, billing_models.OrderRecord{
			ID:               int64(2000 + i),
			UserID:           &uid,
			Currency:         billing_models.CurrencyEUR,
			GrossAmountMinor: 999,
		})
		payments = append(payments, billing_models.UserPaymentHistoryItem{
			PaymentID:        int64(3000 + i),
			Provider:         billing_models.ProviderMollie,
			Status:           "succeeded",
			Currency:         billing_models.CurrencyEUR,
			GrossAmountMinor: 999,
		})
	}
	return products, orders, payments
}

func buildStressPrices(count int, actorID int64) []billing_models.PriceRecord {
	out := make([]billing_models.PriceRecord, 0, count)
	for i := 0; i < count; i++ {
		out = append(out, billing_models.PriceRecord{
			ID:              fmt.Sprintf("11111111-1111-1111-1111-%012d", i+1),
			Name:            fmt.Sprintf("Price Tier #%d", i+1),
			PriceType:       "subscription",
			Active:          true,
			AmountEURMinor:  int64(499 + i*100),
			Version:         1,
			CreatedByUserID: actorID,
		})
	}
	return out
}

func runStressBillingRoute(b *testing.B, mode, method, path string, payload []byte) {
	b.Helper()
	gin.SetMode(gin.TestMode)
	env := test.SetupRealBenchEnvTB(b)

	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	ctx := context.Background()
	userID := ds.PrimaryUserID
	env.SeedRealDataset(b, ctx, ds)

	entDocs := make([]any, 0, stressBillingVolume)
	for i := 0; i < stressBillingVolume && i < len(ds.Users); i++ {
		entDocs = append(entDocs, bson.D{
			{Key: "user_id", Value: ds.Users[i].Lite.ID},
			{Key: "tier", Value: billing_models.TierPlus},
			{Key: "status", Value: billing_models.SubStatusActive},
		})
	}
	if len(entDocs) > 0 {
		_, err := env.MongoDB.Collection("billing.entitlements").InsertMany(ctx, entDocs)
		require.NoError(b, err)
	}
	if mode == test.StressModePostgres {
		require.NoError(b, env.CleanMongo(ctx))
	}

	products, orders, payments := buildStressCommerceData(stressBillingVolume, userID)
	billing_handlers.SetBillingFacade(&stressBillingFacade{
		invoices: buildStressInvoices(stressBillingVolume),
		mode:     mode,
	})
	billing_handlers.SetBillingCommerceFacade(&stressCommerceFacade{
		products: products,
		orders:   orders,
		payments: payments,
	})
	billing_handlers.SetPriceCatalogFacade(&stressPriceCatalogFacade{
		prices: buildStressPrices(stressBillingVolume, userID),
	})
	b.Cleanup(func() {
		billing_handlers.SetBillingFacade(nil)
		billing_handlers.SetBillingCommerceFacade(nil)
		billing_handlers.SetPriceCatalogFacade(nil)
	})

	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("userID", userID)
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
	r.POST("/billing/prices/list", billing_handlers.ListPublicPricesHandler)
	r.POST("/billing/products/list", billing_handlers.ListPublicProductsHandler)
	r.POST("/billing/payments/list", billing_handlers.ListPaymentsHandler)
	r.POST("/billing/orders/list", billing_handlers.ListUserOrdersHandler)
	r.POST("/billing/credit-notes/download", billing_handlers.DownloadCreditNoteHandler)
	r.POST("/admin/billing/products/set", billing_handlers.AdminUpsertProductHandler)
	r.POST("/admin/billing/products/list", billing_handlers.AdminListProductsHandler)
	r.POST("/admin/billing/orders/list", billing_handlers.AdminListOrdersHandler)
	r.POST("/admin/billing/prices/create", billing_handlers.AdminCreatePriceHandler)
	r.POST("/admin/billing/prices/get", billing_handlers.AdminGetPriceHandler)
	r.PUT("/admin/billing/prices/update", billing_handlers.AdminUpdatePriceHandler)
	r.POST("/admin/billing/prices/deactivate", billing_handlers.AdminDeactivatePriceHandler)
	r.POST("/admin/billing/prices/list", billing_handlers.AdminListPricesHandler)

	if mode != test.StressModeRedis {
		_ = env.FlushRedis(ctx)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		var req *http.Request
		if payload != nil {
			req = httptest.NewRequest(method, path, bytes.NewReader(payload))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Idempotency-Key", "stress-idem-key-0001")
			req.Header.Set("X-GeoIP-Country", "FR")
		} else {
			req = httptest.NewRequest(method, path, nil)
		}
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code < 200 || w.Code >= 300 {
			b.Fatalf("[%s] expected 2xx for %s %s, got %d: %s", mode, method, path, w.Code, w.Body.String())
		}
	}
}

var (
	stressCheckoutPayload = []byte(`{"plan_code":"plus_monthly","currency":"EUR","success_url":"https://numan.app/billing/success","cancel_url":"https://numan.app/billing/cancel","consent":{"terms_version":"2026-01","terms_accepted":true,"auto_renewal_accepted":true,"withdrawal_waiver_accepted":true,"waiver_text_hash":"` + strings.Repeat("a", 64) + `"}}`)
	stressPriceID         = uuid.NewString()
)

func BenchmarkStressQuote_Redis(b *testing.B) {
	runStressBillingRoute(b, test.StressModeRedis, http.MethodPost, "/billing/quote", []byte(`{"plan_code":"plus_monthly","currency":"EUR","country_code":"FR"}`))
}
func BenchmarkStressQuote_Mongo(b *testing.B) {
	runStressBillingRoute(b, test.StressModeMongo, http.MethodPost, "/billing/quote", []byte(`{"plan_code":"plus_monthly","currency":"EUR","country_code":"FR"}`))
}
func BenchmarkStressQuote_Postgres(b *testing.B) {
	runStressBillingRoute(b, test.StressModePostgres, http.MethodPost, "/billing/quote", []byte(`{"plan_code":"plus_monthly","currency":"EUR","country_code":"FR"}`))
}

func BenchmarkStressCreateCheckout_Redis(b *testing.B) {
	runStressBillingRoute(b, test.StressModeRedis, http.MethodPost, "/billing/checkout", stressCheckoutPayload)
}
func BenchmarkStressCreateCheckout_Mongo(b *testing.B) {
	runStressBillingRoute(b, test.StressModeMongo, http.MethodPost, "/billing/checkout", stressCheckoutPayload)
}
func BenchmarkStressCreateCheckout_Postgres(b *testing.B) {
	runStressBillingRoute(b, test.StressModePostgres, http.MethodPost, "/billing/checkout", stressCheckoutPayload)
}

func BenchmarkStressGetEntitlement_Redis(b *testing.B) {
	runStressBillingRoute(b, test.StressModeRedis, http.MethodGet, "/billing/entitlement", nil)
}
func BenchmarkStressGetEntitlement_Mongo(b *testing.B) {
	runStressBillingRoute(b, test.StressModeMongo, http.MethodGet, "/billing/entitlement", nil)
}
func BenchmarkStressGetEntitlement_Postgres(b *testing.B) {
	runStressBillingRoute(b, test.StressModePostgres, http.MethodGet, "/billing/entitlement", nil)
}

func BenchmarkStressGetSubscription_Redis(b *testing.B) {
	runStressBillingRoute(b, test.StressModeRedis, http.MethodGet, "/billing/subscription", nil)
}
func BenchmarkStressGetSubscription_Mongo(b *testing.B) {
	runStressBillingRoute(b, test.StressModeMongo, http.MethodGet, "/billing/subscription", nil)
}
func BenchmarkStressGetSubscription_Postgres(b *testing.B) {
	runStressBillingRoute(b, test.StressModePostgres, http.MethodGet, "/billing/subscription", nil)
}

func BenchmarkStressCancelSubscription_Redis(b *testing.B) {
	runStressBillingRoute(b, test.StressModeRedis, http.MethodPost, "/billing/subscription/cancel", []byte(`{"subscription_id":77,"immediate":false}`))
}
func BenchmarkStressCancelSubscription_Mongo(b *testing.B) {
	runStressBillingRoute(b, test.StressModeMongo, http.MethodPost, "/billing/subscription/cancel", []byte(`{"subscription_id":77,"immediate":false}`))
}
func BenchmarkStressCancelSubscription_Postgres(b *testing.B) {
	runStressBillingRoute(b, test.StressModePostgres, http.MethodPost, "/billing/subscription/cancel", []byte(`{"subscription_id":77,"immediate":false}`))
}

func BenchmarkStressListInvoices_Redis(b *testing.B) {
	runStressBillingRoute(b, test.StressModeRedis, http.MethodPost, "/billing/invoices/list", []byte(`{"limit":100,"offset":0}`))
}
func BenchmarkStressListInvoices_Mongo(b *testing.B) {
	runStressBillingRoute(b, test.StressModeMongo, http.MethodPost, "/billing/invoices/list", []byte(`{"limit":100,"offset":0}`))
}
func BenchmarkStressListInvoices_Postgres(b *testing.B) {
	runStressBillingRoute(b, test.StressModePostgres, http.MethodPost, "/billing/invoices/list", []byte(`{"limit":100,"offset":0}`))
}

func BenchmarkStressDownloadInvoice_Redis(b *testing.B) {
	runStressBillingRoute(b, test.StressModeRedis, http.MethodPost, "/billing/invoices/download", []byte(`{"invoice_id":501}`))
}
func BenchmarkStressDownloadInvoice_Mongo(b *testing.B) {
	runStressBillingRoute(b, test.StressModeMongo, http.MethodPost, "/billing/invoices/download", []byte(`{"invoice_id":501}`))
}
func BenchmarkStressDownloadInvoice_Postgres(b *testing.B) {
	runStressBillingRoute(b, test.StressModePostgres, http.MethodPost, "/billing/invoices/download", []byte(`{"invoice_id":501}`))
}

func BenchmarkStressAdminOSSExport_Redis(b *testing.B) {
	runStressBillingRoute(b, test.StressModeRedis, http.MethodPost, "/admin/billing/exports/oss", []byte(`{"year":2026,"quarter":1}`))
}
func BenchmarkStressAdminOSSExport_Mongo(b *testing.B) {
	runStressBillingRoute(b, test.StressModeMongo, http.MethodPost, "/admin/billing/exports/oss", []byte(`{"year":2026,"quarter":1}`))
}
func BenchmarkStressAdminOSSExport_Postgres(b *testing.B) {
	runStressBillingRoute(b, test.StressModePostgres, http.MethodPost, "/admin/billing/exports/oss", []byte(`{"year":2026,"quarter":1}`))
}

func BenchmarkStressAdminEReportingExport_Redis(b *testing.B) {
	runStressBillingRoute(b, test.StressModeRedis, http.MethodPost, "/admin/billing/exports/ereporting", []byte(`{"year":2026,"quarter":1}`))
}
func BenchmarkStressAdminEReportingExport_Mongo(b *testing.B) {
	runStressBillingRoute(b, test.StressModeMongo, http.MethodPost, "/admin/billing/exports/ereporting", []byte(`{"year":2026,"quarter":1}`))
}
func BenchmarkStressAdminEReportingExport_Postgres(b *testing.B) {
	runStressBillingRoute(b, test.StressModePostgres, http.MethodPost, "/admin/billing/exports/ereporting", []byte(`{"year":2026,"quarter":1}`))
}

func BenchmarkStressAdminRefund_Redis(b *testing.B) {
	runStressBillingRoute(b, test.StressModeRedis, http.MethodPost, "/admin/billing/refund", []byte(`{"payment_id":9001,"amount_minor":999,"reason":"customer_request"}`))
}
func BenchmarkStressAdminRefund_Mongo(b *testing.B) {
	runStressBillingRoute(b, test.StressModeMongo, http.MethodPost, "/admin/billing/refund", []byte(`{"payment_id":9001,"amount_minor":999,"reason":"customer_request"}`))
}
func BenchmarkStressAdminRefund_Postgres(b *testing.B) {
	runStressBillingRoute(b, test.StressModePostgres, http.MethodPost, "/admin/billing/refund", []byte(`{"payment_id":9001,"amount_minor":999,"reason":"customer_request"}`))
}

func BenchmarkStressAdminUpsertVATRate_Redis(b *testing.B) {
	runStressBillingRoute(b, test.StressModeRedis, http.MethodPost, "/admin/billing/vat-rates/set", []byte(`{"country_code":"FR","rate_bps":2000,"rate_type":"standard","effective_from_ms":1700000000000,"legislation_ref":"CGI art. 278"}`))
}
func BenchmarkStressAdminUpsertVATRate_Mongo(b *testing.B) {
	runStressBillingRoute(b, test.StressModeMongo, http.MethodPost, "/admin/billing/vat-rates/set", []byte(`{"country_code":"FR","rate_bps":2000,"rate_type":"standard","effective_from_ms":1700000000000,"legislation_ref":"CGI art. 278"}`))
}
func BenchmarkStressAdminUpsertVATRate_Postgres(b *testing.B) {
	runStressBillingRoute(b, test.StressModePostgres, http.MethodPost, "/admin/billing/vat-rates/set", []byte(`{"country_code":"FR","rate_bps":2000,"rate_type":"standard","effective_from_ms":1700000000000,"legislation_ref":"CGI art. 278"}`))
}

func BenchmarkStressListPublicPrices_Redis(b *testing.B) {
	runStressBillingRoute(b, test.StressModeRedis, http.MethodPost, "/billing/prices/list", []byte(`{"currency":"EUR"}`))
}
func BenchmarkStressListPublicPrices_Mongo(b *testing.B) {
	runStressBillingRoute(b, test.StressModeMongo, http.MethodPost, "/billing/prices/list", []byte(`{"currency":"EUR"}`))
}
func BenchmarkStressListPublicPrices_Postgres(b *testing.B) {
	runStressBillingRoute(b, test.StressModePostgres, http.MethodPost, "/billing/prices/list", []byte(`{"currency":"EUR"}`))
}

func BenchmarkStressListPublicProducts_Redis(b *testing.B) {
	runStressBillingRoute(b, test.StressModeRedis, http.MethodPost, "/billing/products/list", []byte(`{"limit":100}`))
}
func BenchmarkStressListPublicProducts_Mongo(b *testing.B) {
	runStressBillingRoute(b, test.StressModeMongo, http.MethodPost, "/billing/products/list", []byte(`{"limit":100}`))
}
func BenchmarkStressListPublicProducts_Postgres(b *testing.B) {
	runStressBillingRoute(b, test.StressModePostgres, http.MethodPost, "/billing/products/list", []byte(`{"limit":100}`))
}

func BenchmarkStressListPayments_Redis(b *testing.B) {
	runStressBillingRoute(b, test.StressModeRedis, http.MethodPost, "/billing/payments/list", []byte(`{"limit":100,"offset":0}`))
}
func BenchmarkStressListPayments_Mongo(b *testing.B) {
	runStressBillingRoute(b, test.StressModeMongo, http.MethodPost, "/billing/payments/list", []byte(`{"limit":100,"offset":0}`))
}
func BenchmarkStressListPayments_Postgres(b *testing.B) {
	runStressBillingRoute(b, test.StressModePostgres, http.MethodPost, "/billing/payments/list", []byte(`{"limit":100,"offset":0}`))
}

func BenchmarkStressListUserOrders_Redis(b *testing.B) {
	runStressBillingRoute(b, test.StressModeRedis, http.MethodPost, "/billing/orders/list", []byte(`{"limit":100,"offset":0}`))
}
func BenchmarkStressListUserOrders_Mongo(b *testing.B) {
	runStressBillingRoute(b, test.StressModeMongo, http.MethodPost, "/billing/orders/list", []byte(`{"limit":100,"offset":0}`))
}
func BenchmarkStressListUserOrders_Postgres(b *testing.B) {
	runStressBillingRoute(b, test.StressModePostgres, http.MethodPost, "/billing/orders/list", []byte(`{"limit":100,"offset":0}`))
}

func BenchmarkStressDownloadCreditNote_Redis(b *testing.B) {
	runStressBillingRoute(b, test.StressModeRedis, http.MethodPost, "/billing/credit-notes/download", []byte(`{"credit_note_id":601}`))
}
func BenchmarkStressDownloadCreditNote_Mongo(b *testing.B) {
	runStressBillingRoute(b, test.StressModeMongo, http.MethodPost, "/billing/credit-notes/download", []byte(`{"credit_note_id":601}`))
}
func BenchmarkStressDownloadCreditNote_Postgres(b *testing.B) {
	runStressBillingRoute(b, test.StressModePostgres, http.MethodPost, "/billing/credit-notes/download", []byte(`{"credit_note_id":601}`))
}

func BenchmarkStressAdminUpsertProduct_Redis(b *testing.B) {
	runStressBillingRoute(b, test.StressModeRedis, http.MethodPost, "/admin/billing/products/set", []byte(`{"sku":"plus_pass","kind":"subscription","name":"Numan Plus","plan_code":"plus_monthly"}`))
}
func BenchmarkStressAdminUpsertProduct_Mongo(b *testing.B) {
	runStressBillingRoute(b, test.StressModeMongo, http.MethodPost, "/admin/billing/products/set", []byte(`{"sku":"plus_pass","kind":"subscription","name":"Numan Plus","plan_code":"plus_monthly"}`))
}
func BenchmarkStressAdminUpsertProduct_Postgres(b *testing.B) {
	runStressBillingRoute(b, test.StressModePostgres, http.MethodPost, "/admin/billing/products/set", []byte(`{"sku":"plus_pass","kind":"subscription","name":"Numan Plus","plan_code":"plus_monthly"}`))
}

func BenchmarkStressAdminListProducts_Redis(b *testing.B) {
	runStressBillingRoute(b, test.StressModeRedis, http.MethodPost, "/admin/billing/products/list", []byte(`{"limit":100}`))
}
func BenchmarkStressAdminListProducts_Mongo(b *testing.B) {
	runStressBillingRoute(b, test.StressModeMongo, http.MethodPost, "/admin/billing/products/list", []byte(`{"limit":100}`))
}
func BenchmarkStressAdminListProducts_Postgres(b *testing.B) {
	runStressBillingRoute(b, test.StressModePostgres, http.MethodPost, "/admin/billing/products/list", []byte(`{"limit":100}`))
}

func BenchmarkStressAdminListOrders_Redis(b *testing.B) {
	runStressBillingRoute(b, test.StressModeRedis, http.MethodPost, "/admin/billing/orders/list", []byte(`{"limit":100}`))
}
func BenchmarkStressAdminListOrders_Mongo(b *testing.B) {
	runStressBillingRoute(b, test.StressModeMongo, http.MethodPost, "/admin/billing/orders/list", []byte(`{"limit":100}`))
}
func BenchmarkStressAdminListOrders_Postgres(b *testing.B) {
	runStressBillingRoute(b, test.StressModePostgres, http.MethodPost, "/admin/billing/orders/list", []byte(`{"limit":100}`))
}

func BenchmarkStressAdminCreatePrice_Redis(b *testing.B) {
	runStressBillingRoute(b, test.StressModeRedis, http.MethodPost, "/admin/billing/prices/create", []byte(`{"name":"Gold","price_type":"subscription","billing_interval":"month","billing_interval_count":1,"amount_eur_minor":999,"auto_convert":true}`))
}
func BenchmarkStressAdminCreatePrice_Mongo(b *testing.B) {
	runStressBillingRoute(b, test.StressModeMongo, http.MethodPost, "/admin/billing/prices/create", []byte(`{"name":"Gold","price_type":"subscription","billing_interval":"month","billing_interval_count":1,"amount_eur_minor":999,"auto_convert":true}`))
}
func BenchmarkStressAdminCreatePrice_Postgres(b *testing.B) {
	runStressBillingRoute(b, test.StressModePostgres, http.MethodPost, "/admin/billing/prices/create", []byte(`{"name":"Gold","price_type":"subscription","billing_interval":"month","billing_interval_count":1,"amount_eur_minor":999,"auto_convert":true}`))
}

func BenchmarkStressAdminGetPrice_Redis(b *testing.B) {
	runStressBillingRoute(b, test.StressModeRedis, http.MethodPost, "/admin/billing/prices/get", []byte(fmt.Sprintf(`{"price_id":"%s"}`, stressPriceID)))
}
func BenchmarkStressAdminGetPrice_Mongo(b *testing.B) {
	runStressBillingRoute(b, test.StressModeMongo, http.MethodPost, "/admin/billing/prices/get", []byte(fmt.Sprintf(`{"price_id":"%s"}`, stressPriceID)))
}
func BenchmarkStressAdminGetPrice_Postgres(b *testing.B) {
	runStressBillingRoute(b, test.StressModePostgres, http.MethodPost, "/admin/billing/prices/get", []byte(fmt.Sprintf(`{"price_id":"%s"}`, stressPriceID)))
}

func BenchmarkStressAdminUpdatePrice_Redis(b *testing.B) {
	runStressBillingRoute(b, test.StressModeRedis, http.MethodPut, "/admin/billing/prices/update", []byte(fmt.Sprintf(`{"price_id":"%s","name":"Gold V2","price_type":"one_time","expected_version":1,"amount_eur_minor":1299}`, stressPriceID)))
}
func BenchmarkStressAdminUpdatePrice_Mongo(b *testing.B) {
	runStressBillingRoute(b, test.StressModeMongo, http.MethodPut, "/admin/billing/prices/update", []byte(fmt.Sprintf(`{"price_id":"%s","name":"Gold V2","price_type":"one_time","expected_version":1,"amount_eur_minor":1299}`, stressPriceID)))
}
func BenchmarkStressAdminUpdatePrice_Postgres(b *testing.B) {
	runStressBillingRoute(b, test.StressModePostgres, http.MethodPut, "/admin/billing/prices/update", []byte(fmt.Sprintf(`{"price_id":"%s","name":"Gold V2","price_type":"one_time","expected_version":1,"amount_eur_minor":1299}`, stressPriceID)))
}

func BenchmarkStressAdminDeactivatePrice_Redis(b *testing.B) {
	runStressBillingRoute(b, test.StressModeRedis, http.MethodPost, "/admin/billing/prices/deactivate", []byte(fmt.Sprintf(`{"price_id":"%s","expected_version":1}`, stressPriceID)))
}
func BenchmarkStressAdminDeactivatePrice_Mongo(b *testing.B) {
	runStressBillingRoute(b, test.StressModeMongo, http.MethodPost, "/admin/billing/prices/deactivate", []byte(fmt.Sprintf(`{"price_id":"%s","expected_version":1}`, stressPriceID)))
}
func BenchmarkStressAdminDeactivatePrice_Postgres(b *testing.B) {
	runStressBillingRoute(b, test.StressModePostgres, http.MethodPost, "/admin/billing/prices/deactivate", []byte(fmt.Sprintf(`{"price_id":"%s","expected_version":1}`, stressPriceID)))
}

func BenchmarkStressAdminListPrices_Redis(b *testing.B) {
	runStressBillingRoute(b, test.StressModeRedis, http.MethodPost, "/admin/billing/prices/list", []byte(`{"limit":100}`))
}
func BenchmarkStressAdminListPrices_Mongo(b *testing.B) {
	runStressBillingRoute(b, test.StressModeMongo, http.MethodPost, "/admin/billing/prices/list", []byte(`{"limit":100}`))
}
func BenchmarkStressAdminListPrices_Postgres(b *testing.B) {
	runStressBillingRoute(b, test.StressModePostgres, http.MethodPost, "/admin/billing/prices/list", []byte(`{"limit":100}`))
}

func stressBillingBenchmarks() []test.StressBenchEntry {
	vol := fmt.Sprintf("%d items", stressBillingVolume)
	return []test.StressBenchEntry{
		{Name: "BenchmarkStressQuote_Redis", Route: "POST /billing/quote", Mode: test.StressModeRedis, Volume: vol, Fn: BenchmarkStressQuote_Redis},
		{Name: "BenchmarkStressQuote_Mongo", Route: "POST /billing/quote", Mode: test.StressModeMongo, Volume: vol, Fn: BenchmarkStressQuote_Mongo},
		{Name: "BenchmarkStressQuote_Postgres", Route: "POST /billing/quote", Mode: test.StressModePostgres, Volume: vol, Fn: BenchmarkStressQuote_Postgres},

		{Name: "BenchmarkStressCreateCheckout_Redis", Route: "POST /billing/checkout", Mode: test.StressModeRedis, Volume: vol, Fn: BenchmarkStressCreateCheckout_Redis},
		{Name: "BenchmarkStressCreateCheckout_Mongo", Route: "POST /billing/checkout", Mode: test.StressModeMongo, Volume: vol, Fn: BenchmarkStressCreateCheckout_Mongo},
		{Name: "BenchmarkStressCreateCheckout_Postgres", Route: "POST /billing/checkout", Mode: test.StressModePostgres, Volume: vol, Fn: BenchmarkStressCreateCheckout_Postgres},

		{Name: "BenchmarkStressGetEntitlement_Redis", Route: "GET /billing/entitlement", Mode: test.StressModeRedis, Volume: vol, Fn: BenchmarkStressGetEntitlement_Redis},
		{Name: "BenchmarkStressGetEntitlement_Mongo", Route: "GET /billing/entitlement", Mode: test.StressModeMongo, Volume: vol, Fn: BenchmarkStressGetEntitlement_Mongo},
		{Name: "BenchmarkStressGetEntitlement_Postgres", Route: "GET /billing/entitlement", Mode: test.StressModePostgres, Volume: vol, Fn: BenchmarkStressGetEntitlement_Postgres},

		{Name: "BenchmarkStressGetSubscription_Redis", Route: "GET /billing/subscription", Mode: test.StressModeRedis, Volume: vol, Fn: BenchmarkStressGetSubscription_Redis},
		{Name: "BenchmarkStressGetSubscription_Mongo", Route: "GET /billing/subscription", Mode: test.StressModeMongo, Volume: vol, Fn: BenchmarkStressGetSubscription_Mongo},
		{Name: "BenchmarkStressGetSubscription_Postgres", Route: "GET /billing/subscription", Mode: test.StressModePostgres, Volume: vol, Fn: BenchmarkStressGetSubscription_Postgres},

		{Name: "BenchmarkStressCancelSubscription_Redis", Route: "POST /billing/subscription/cancel", Mode: test.StressModeRedis, Volume: vol, Fn: BenchmarkStressCancelSubscription_Redis},
		{Name: "BenchmarkStressCancelSubscription_Mongo", Route: "POST /billing/subscription/cancel", Mode: test.StressModeMongo, Volume: vol, Fn: BenchmarkStressCancelSubscription_Mongo},
		{Name: "BenchmarkStressCancelSubscription_Postgres", Route: "POST /billing/subscription/cancel", Mode: test.StressModePostgres, Volume: vol, Fn: BenchmarkStressCancelSubscription_Postgres},

		{Name: "BenchmarkStressListInvoices_Redis", Route: "POST /billing/invoices/list", Mode: test.StressModeRedis, Volume: vol, Fn: BenchmarkStressListInvoices_Redis},
		{Name: "BenchmarkStressListInvoices_Mongo", Route: "POST /billing/invoices/list", Mode: test.StressModeMongo, Volume: vol, Fn: BenchmarkStressListInvoices_Mongo},
		{Name: "BenchmarkStressListInvoices_Postgres", Route: "POST /billing/invoices/list", Mode: test.StressModePostgres, Volume: vol, Fn: BenchmarkStressListInvoices_Postgres},

		{Name: "BenchmarkStressDownloadInvoice_Redis", Route: "POST /billing/invoices/download", Mode: test.StressModeRedis, Volume: vol, Fn: BenchmarkStressDownloadInvoice_Redis},
		{Name: "BenchmarkStressDownloadInvoice_Mongo", Route: "POST /billing/invoices/download", Mode: test.StressModeMongo, Volume: vol, Fn: BenchmarkStressDownloadInvoice_Mongo},
		{Name: "BenchmarkStressDownloadInvoice_Postgres", Route: "POST /billing/invoices/download", Mode: test.StressModePostgres, Volume: vol, Fn: BenchmarkStressDownloadInvoice_Postgres},

		{Name: "BenchmarkStressAdminOSSExport_Redis", Route: "POST /admin/billing/exports/oss", Mode: test.StressModeRedis, Volume: vol, Fn: BenchmarkStressAdminOSSExport_Redis},
		{Name: "BenchmarkStressAdminOSSExport_Mongo", Route: "POST /admin/billing/exports/oss", Mode: test.StressModeMongo, Volume: vol, Fn: BenchmarkStressAdminOSSExport_Mongo},
		{Name: "BenchmarkStressAdminOSSExport_Postgres", Route: "POST /admin/billing/exports/oss", Mode: test.StressModePostgres, Volume: vol, Fn: BenchmarkStressAdminOSSExport_Postgres},

		{Name: "BenchmarkStressAdminEReportingExport_Redis", Route: "POST /admin/billing/exports/ereporting", Mode: test.StressModeRedis, Volume: vol, Fn: BenchmarkStressAdminEReportingExport_Redis},
		{Name: "BenchmarkStressAdminEReportingExport_Mongo", Route: "POST /admin/billing/exports/ereporting", Mode: test.StressModeMongo, Volume: vol, Fn: BenchmarkStressAdminEReportingExport_Mongo},
		{Name: "BenchmarkStressAdminEReportingExport_Postgres", Route: "POST /admin/billing/exports/ereporting", Mode: test.StressModePostgres, Volume: vol, Fn: BenchmarkStressAdminEReportingExport_Postgres},

		{Name: "BenchmarkStressAdminRefund_Redis", Route: "POST /admin/billing/refund", Mode: test.StressModeRedis, Volume: vol, Fn: BenchmarkStressAdminRefund_Redis},
		{Name: "BenchmarkStressAdminRefund_Mongo", Route: "POST /admin/billing/refund", Mode: test.StressModeMongo, Volume: vol, Fn: BenchmarkStressAdminRefund_Mongo},
		{Name: "BenchmarkStressAdminRefund_Postgres", Route: "POST /admin/billing/refund", Mode: test.StressModePostgres, Volume: vol, Fn: BenchmarkStressAdminRefund_Postgres},

		{Name: "BenchmarkStressAdminUpsertVATRate_Redis", Route: "POST /admin/billing/vat-rates/set", Mode: test.StressModeRedis, Volume: vol, Fn: BenchmarkStressAdminUpsertVATRate_Redis},
		{Name: "BenchmarkStressAdminUpsertVATRate_Mongo", Route: "POST /admin/billing/vat-rates/set", Mode: test.StressModeMongo, Volume: vol, Fn: BenchmarkStressAdminUpsertVATRate_Mongo},
		{Name: "BenchmarkStressAdminUpsertVATRate_Postgres", Route: "POST /admin/billing/vat-rates/set", Mode: test.StressModePostgres, Volume: vol, Fn: BenchmarkStressAdminUpsertVATRate_Postgres},

		{Name: "BenchmarkStressListPublicPrices_Redis", Route: "POST /billing/prices/list", Mode: test.StressModeRedis, Volume: vol, Fn: BenchmarkStressListPublicPrices_Redis},
		{Name: "BenchmarkStressListPublicPrices_Mongo", Route: "POST /billing/prices/list", Mode: test.StressModeMongo, Volume: vol, Fn: BenchmarkStressListPublicPrices_Mongo},
		{Name: "BenchmarkStressListPublicPrices_Postgres", Route: "POST /billing/prices/list", Mode: test.StressModePostgres, Volume: vol, Fn: BenchmarkStressListPublicPrices_Postgres},

		{Name: "BenchmarkStressListPublicProducts_Redis", Route: "POST /billing/products/list", Mode: test.StressModeRedis, Volume: vol, Fn: BenchmarkStressListPublicProducts_Redis},
		{Name: "BenchmarkStressListPublicProducts_Mongo", Route: "POST /billing/products/list", Mode: test.StressModeMongo, Volume: vol, Fn: BenchmarkStressListPublicProducts_Mongo},
		{Name: "BenchmarkStressListPublicProducts_Postgres", Route: "POST /billing/products/list", Mode: test.StressModePostgres, Volume: vol, Fn: BenchmarkStressListPublicProducts_Postgres},

		{Name: "BenchmarkStressListPayments_Redis", Route: "POST /billing/payments/list", Mode: test.StressModeRedis, Volume: vol, Fn: BenchmarkStressListPayments_Redis},
		{Name: "BenchmarkStressListPayments_Mongo", Route: "POST /billing/payments/list", Mode: test.StressModeMongo, Volume: vol, Fn: BenchmarkStressListPayments_Mongo},
		{Name: "BenchmarkStressListPayments_Postgres", Route: "POST /billing/payments/list", Mode: test.StressModePostgres, Volume: vol, Fn: BenchmarkStressListPayments_Postgres},

		{Name: "BenchmarkStressListUserOrders_Redis", Route: "POST /billing/orders/list", Mode: test.StressModeRedis, Volume: vol, Fn: BenchmarkStressListUserOrders_Redis},
		{Name: "BenchmarkStressListUserOrders_Mongo", Route: "POST /billing/orders/list", Mode: test.StressModeMongo, Volume: vol, Fn: BenchmarkStressListUserOrders_Mongo},
		{Name: "BenchmarkStressListUserOrders_Postgres", Route: "POST /billing/orders/list", Mode: test.StressModePostgres, Volume: vol, Fn: BenchmarkStressListUserOrders_Postgres},

		{Name: "BenchmarkStressDownloadCreditNote_Redis", Route: "POST /billing/credit-notes/download", Mode: test.StressModeRedis, Volume: vol, Fn: BenchmarkStressDownloadCreditNote_Redis},
		{Name: "BenchmarkStressDownloadCreditNote_Mongo", Route: "POST /billing/credit-notes/download", Mode: test.StressModeMongo, Volume: vol, Fn: BenchmarkStressDownloadCreditNote_Mongo},
		{Name: "BenchmarkStressDownloadCreditNote_Postgres", Route: "POST /billing/credit-notes/download", Mode: test.StressModePostgres, Volume: vol, Fn: BenchmarkStressDownloadCreditNote_Postgres},

		{Name: "BenchmarkStressAdminUpsertProduct_Redis", Route: "POST /admin/billing/products/set", Mode: test.StressModeRedis, Volume: vol, Fn: BenchmarkStressAdminUpsertProduct_Redis},
		{Name: "BenchmarkStressAdminUpsertProduct_Mongo", Route: "POST /admin/billing/products/set", Mode: test.StressModeMongo, Volume: vol, Fn: BenchmarkStressAdminUpsertProduct_Mongo},
		{Name: "BenchmarkStressAdminUpsertProduct_Postgres", Route: "POST /admin/billing/products/set", Mode: test.StressModePostgres, Volume: vol, Fn: BenchmarkStressAdminUpsertProduct_Postgres},

		{Name: "BenchmarkStressAdminListProducts_Redis", Route: "POST /admin/billing/products/list", Mode: test.StressModeRedis, Volume: vol, Fn: BenchmarkStressAdminListProducts_Redis},
		{Name: "BenchmarkStressAdminListProducts_Mongo", Route: "POST /admin/billing/products/list", Mode: test.StressModeMongo, Volume: vol, Fn: BenchmarkStressAdminListProducts_Mongo},
		{Name: "BenchmarkStressAdminListProducts_Postgres", Route: "POST /admin/billing/products/list", Mode: test.StressModePostgres, Volume: vol, Fn: BenchmarkStressAdminListProducts_Postgres},

		{Name: "BenchmarkStressAdminListOrders_Redis", Route: "POST /admin/billing/orders/list", Mode: test.StressModeRedis, Volume: vol, Fn: BenchmarkStressAdminListOrders_Redis},
		{Name: "BenchmarkStressAdminListOrders_Mongo", Route: "POST /admin/billing/orders/list", Mode: test.StressModeMongo, Volume: vol, Fn: BenchmarkStressAdminListOrders_Mongo},
		{Name: "BenchmarkStressAdminListOrders_Postgres", Route: "POST /admin/billing/orders/list", Mode: test.StressModePostgres, Volume: vol, Fn: BenchmarkStressAdminListOrders_Postgres},

		{Name: "BenchmarkStressAdminCreatePrice_Redis", Route: "POST /admin/billing/prices/create", Mode: test.StressModeRedis, Volume: vol, Fn: BenchmarkStressAdminCreatePrice_Redis},
		{Name: "BenchmarkStressAdminCreatePrice_Mongo", Route: "POST /admin/billing/prices/create", Mode: test.StressModeMongo, Volume: vol, Fn: BenchmarkStressAdminCreatePrice_Mongo},
		{Name: "BenchmarkStressAdminCreatePrice_Postgres", Route: "POST /admin/billing/prices/create", Mode: test.StressModePostgres, Volume: vol, Fn: BenchmarkStressAdminCreatePrice_Postgres},

		{Name: "BenchmarkStressAdminGetPrice_Redis", Route: "POST /admin/billing/prices/get", Mode: test.StressModeRedis, Volume: vol, Fn: BenchmarkStressAdminGetPrice_Redis},
		{Name: "BenchmarkStressAdminGetPrice_Mongo", Route: "POST /admin/billing/prices/get", Mode: test.StressModeMongo, Volume: vol, Fn: BenchmarkStressAdminGetPrice_Mongo},
		{Name: "BenchmarkStressAdminGetPrice_Postgres", Route: "POST /admin/billing/prices/get", Mode: test.StressModePostgres, Volume: vol, Fn: BenchmarkStressAdminGetPrice_Postgres},

		{Name: "BenchmarkStressAdminUpdatePrice_Redis", Route: "PUT /admin/billing/prices/update", Mode: test.StressModeRedis, Volume: vol, Fn: BenchmarkStressAdminUpdatePrice_Redis},
		{Name: "BenchmarkStressAdminUpdatePrice_Mongo", Route: "PUT /admin/billing/prices/update", Mode: test.StressModeMongo, Volume: vol, Fn: BenchmarkStressAdminUpdatePrice_Mongo},
		{Name: "BenchmarkStressAdminUpdatePrice_Postgres", Route: "PUT /admin/billing/prices/update", Mode: test.StressModePostgres, Volume: vol, Fn: BenchmarkStressAdminUpdatePrice_Postgres},

		{Name: "BenchmarkStressAdminDeactivatePrice_Redis", Route: "POST /admin/billing/prices/deactivate", Mode: test.StressModeRedis, Volume: vol, Fn: BenchmarkStressAdminDeactivatePrice_Redis},
		{Name: "BenchmarkStressAdminDeactivatePrice_Mongo", Route: "POST /admin/billing/prices/deactivate", Mode: test.StressModeMongo, Volume: vol, Fn: BenchmarkStressAdminDeactivatePrice_Mongo},
		{Name: "BenchmarkStressAdminDeactivatePrice_Postgres", Route: "POST /admin/billing/prices/deactivate", Mode: test.StressModePostgres, Volume: vol, Fn: BenchmarkStressAdminDeactivatePrice_Postgres},

		{Name: "BenchmarkStressAdminListPrices_Redis", Route: "POST /admin/billing/prices/list", Mode: test.StressModeRedis, Volume: vol, Fn: BenchmarkStressAdminListPrices_Redis},
		{Name: "BenchmarkStressAdminListPrices_Mongo", Route: "POST /admin/billing/prices/list", Mode: test.StressModeMongo, Volume: vol, Fn: BenchmarkStressAdminListPrices_Mongo},
		{Name: "BenchmarkStressAdminListPrices_Postgres", Route: "POST /admin/billing/prices/list", Mode: test.StressModePostgres, Volume: vol, Fn: BenchmarkStressAdminListPrices_Postgres},
	}
}
