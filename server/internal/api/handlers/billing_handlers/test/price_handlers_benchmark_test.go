package billing_handlers_benchmark_test

import (
	"context"
	"fmt"
	"net/http"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/billing_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/billing_models"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

var benchPriceUUID = uuid.NewString()

type benchPriceCatalogFacade struct{}

func (m *benchPriceCatalogFacade) AdminCreatePrice(_ context.Context, actorID int64, req billing_models.AdminCreatePriceRequest) (billing_models.PriceRecord, error) {
	return billing_models.PriceRecord{ID: benchPriceUUID, Name: req.Name, PriceType: req.PriceType, Active: true, AmountEURMinor: req.AmountEURMinor, Version: 1, CreatedByUserID: actorID}, nil
}
func (m *benchPriceCatalogFacade) AdminGetPrice(_ context.Context, _ int64, req billing_models.AdminGetPriceRequest) (billing_models.AdminPriceResponse, error) {
	return billing_models.AdminPriceResponse{Price: billing_models.PriceRecord{ID: req.PriceID, Active: true, AmountEURMinor: 999, Version: 1}}, nil
}
func (m *benchPriceCatalogFacade) AdminUpdatePrice(_ context.Context, actorID int64, req billing_models.AdminUpdatePriceRequest) (billing_models.PriceRecord, error) {
	return billing_models.PriceRecord{ID: req.PriceID, Name: req.Name, Version: req.ExpectedVersion + 1, UpdatedByUserID: actorID}, nil
}
func (m *benchPriceCatalogFacade) AdminDeactivatePrice(_ context.Context, actorID int64, req billing_models.AdminDeactivatePriceRequest) (billing_models.PriceRecord, error) {
	return billing_models.PriceRecord{ID: req.PriceID, Active: false, Version: 2, UpdatedByUserID: actorID}, nil
}
func (m *benchPriceCatalogFacade) AdminListPrices(_ context.Context, _ int64, _ billing_models.AdminListPricesRequest) (billing_models.AdminListPricesResponse, error) {
	return billing_models.AdminListPricesResponse{Prices: []billing_models.PriceRecord{}, Count: 0}, nil
}

func setupPriceBenchRouter(b *testing.B) *gin.Engine {
	b.Helper()
	gin.SetMode(gin.TestMode)
	billing_handlers.SetPriceCatalogFacade(&benchPriceCatalogFacade{})
	b.Cleanup(func() { billing_handlers.SetPriceCatalogFacade(nil) })

	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("userID", int64(7777))
		c.Next()
	})
	r.POST("/admin/billing/prices/create", billing_handlers.AdminCreatePriceHandler)
	r.POST("/admin/billing/prices/get", billing_handlers.AdminGetPriceHandler)
	r.PUT("/admin/billing/prices/update", billing_handlers.AdminUpdatePriceHandler)
	r.POST("/admin/billing/prices/deactivate", billing_handlers.AdminDeactivatePriceHandler)
	r.POST("/admin/billing/prices/list", billing_handlers.AdminListPricesHandler)
	return r
}

func BenchmarkAdminCreatePriceHandler(b *testing.B) {
	runBillingBench(b, setupPriceBenchRouter(b), http.MethodPost, "/admin/billing/prices/create",
		[]byte(`{"name":"Gold","price_type":"subscription","billing_interval":"month","billing_interval_count":1,"amount_eur_minor":999,"auto_convert":true}`))
}
func BenchmarkAdminGetPriceHandler(b *testing.B) {
	id := uuid.NewString()
	runBillingBench(b, setupPriceBenchRouter(b), http.MethodPost, "/admin/billing/prices/get", []byte(fmt.Sprintf(`{"price_id":"%s"}`, id)))
}
func BenchmarkAdminUpdatePriceHandler(b *testing.B) {
	id := uuid.NewString()
	runBillingBench(b, setupPriceBenchRouter(b), http.MethodPut, "/admin/billing/prices/update",
		[]byte(fmt.Sprintf(`{"price_id":"%s","name":"Gold V2","price_type":"one_time","expected_version":1,"amount_eur_minor":1299}`, id)))
}
func BenchmarkAdminDeactivatePriceHandler(b *testing.B) {
	id := uuid.NewString()
	runBillingBench(b, setupPriceBenchRouter(b), http.MethodPost, "/admin/billing/prices/deactivate",
		[]byte(fmt.Sprintf(`{"price_id":"%s","expected_version":1}`, id)))
}
func BenchmarkAdminListPricesHandler(b *testing.B) {
	runBillingBench(b, setupPriceBenchRouter(b), http.MethodPost, "/admin/billing/prices/list", []byte(`{"limit":20}`))
}
