package billing_handlers_benchmark_test

import (
	"context"
	"net/http"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/billing_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/billing_models"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

var (
	benchCreditNotePDF = []byte("%PDF-1.4\n%%EOF\n")
	benchProductUUID   = uuid.NewString()
)

type benchCommerceFacade struct{}

func (m *benchCommerceFacade) ListPublicPrices(_ context.Context, _ billing_models.ListPublicPricesRequest) (billing_models.ListPublicPricesResponse, error) {
	return billing_models.ListPublicPricesResponse{Currency: billing_models.CurrencyEUR}, nil
}
func (m *benchCommerceFacade) ListUserPayments(_ context.Context, _ int64, req billing_models.ListPaymentsRequest) (billing_models.ListPaymentsResponse, error) {
	return billing_models.ListPaymentsResponse{Limit: req.Limit, Offset: req.Offset}, nil
}
func (m *benchCommerceFacade) DownloadUserCreditNotePDF(_ context.Context, _, _ int64) ([]byte, string, error) {
	return benchCreditNotePDF, "AVO-2026-000001.pdf", nil
}
func (m *benchCommerceFacade) AdminUpsertProduct(_ context.Context, _ int64, req billing_models.AdminUpsertProductRequest) (billing_models.ProductRecord, error) {
	return billing_models.ProductRecord{ID: benchProductUUID, SKU: req.SKU, Kind: req.Kind, Name: req.Name, Active: true}, nil
}
func (m *benchCommerceFacade) ListProducts(_ context.Context, _ billing_models.ListProductsRequest, _ bool) (billing_models.ListProductsResponse, error) {
	return billing_models.ListProductsResponse{}, nil
}
func (m *benchCommerceFacade) ListUserOrders(_ context.Context, _ int64, _ billing_models.ListOrdersRequest) (billing_models.ListOrdersResponse, error) {
	return billing_models.ListOrdersResponse{}, nil
}
func (m *benchCommerceFacade) ListAdminOrders(_ context.Context, _ int64, _ billing_models.ListOrdersRequest) (billing_models.ListOrdersResponse, error) {
	return billing_models.ListOrdersResponse{}, nil
}

func setupCommerceBenchRouter(b *testing.B) *gin.Engine {
	b.Helper()
	gin.SetMode(gin.TestMode)
	billing_handlers.SetBillingCommerceFacade(&benchCommerceFacade{})
	b.Cleanup(func() { billing_handlers.SetBillingCommerceFacade(nil) })

	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("userID", int64(1001))
		c.Next()
	})
	r.POST("/billing/prices/list", billing_handlers.ListPublicPricesHandler)
	r.POST("/billing/products/list", billing_handlers.ListPublicProductsHandler)
	r.POST("/billing/payments/list", billing_handlers.ListPaymentsHandler)
	r.POST("/billing/orders/list", billing_handlers.ListUserOrdersHandler)
	r.POST("/billing/credit-notes/download", billing_handlers.DownloadCreditNoteHandler)
	r.POST("/admin/billing/products/set", billing_handlers.AdminUpsertProductHandler)
	r.POST("/admin/billing/products/list", billing_handlers.AdminListProductsHandler)
	r.POST("/admin/billing/orders/list", billing_handlers.AdminListOrdersHandler)
	return r
}

func BenchmarkListPublicPricesHandler(b *testing.B) {
	runBillingBench(b, setupCommerceBenchRouter(b), http.MethodPost, "/billing/prices/list", []byte(`{"currency":"EUR"}`))
}
func BenchmarkListPublicProductsHandler(b *testing.B) {
	runBillingBench(b, setupCommerceBenchRouter(b), http.MethodPost, "/billing/products/list", []byte(`{"limit":20}`))
}
func BenchmarkListPaymentsHandler(b *testing.B) {
	runBillingBench(b, setupCommerceBenchRouter(b), http.MethodPost, "/billing/payments/list", []byte(`{"limit":20,"offset":0}`))
}
func BenchmarkListUserOrdersHandler(b *testing.B) {
	runBillingBench(b, setupCommerceBenchRouter(b), http.MethodPost, "/billing/orders/list", []byte(`{"limit":20,"offset":0}`))
}
func BenchmarkDownloadCreditNoteHandler(b *testing.B) {
	runBillingBench(b, setupCommerceBenchRouter(b), http.MethodPost, "/billing/credit-notes/download", []byte(`{"credit_note_id":601}`))
}
func BenchmarkAdminUpsertProductHandler(b *testing.B) {
	runBillingBench(b, setupCommerceBenchRouter(b), http.MethodPost, "/admin/billing/products/set", []byte(`{"sku":"plus_pass","kind":"subscription","name":"Numan Plus","plan_code":"plus_monthly"}`))
}
func BenchmarkAdminListProductsHandler(b *testing.B) {
	runBillingBench(b, setupCommerceBenchRouter(b), http.MethodPost, "/admin/billing/products/list", []byte(`{"limit":20}`))
}
func BenchmarkAdminListOrdersHandler(b *testing.B) {
	runBillingBench(b, setupCommerceBenchRouter(b), http.MethodPost, "/admin/billing/orders/list", []byte(`{"limit":20}`))
}
