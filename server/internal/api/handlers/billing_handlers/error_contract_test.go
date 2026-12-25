package billing_handlers_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/billing_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/billing_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type noopBillingFacade struct{}

func (noopBillingFacade) GetQuote(context.Context, int64, string, billing_models.QuoteRequest) (billing_models.QuoteResponse, error) {
	return billing_models.QuoteResponse{}, nil
}
func (noopBillingFacade) CreateCheckout(context.Context, int64, string, string, string, string, billing_models.CreateCheckoutRequest) (billing_models.CreateCheckoutResponse, error) {
	return billing_models.CreateCheckoutResponse{}, nil
}
func (noopBillingFacade) GetEntitlement(context.Context, int64) (billing_models.EntitlementView, error) {
	return billing_models.EntitlementView{}, nil
}
func (noopBillingFacade) GetSubscription(context.Context, int64) (billing_models.SubscriptionRecord, error) {
	return billing_models.SubscriptionRecord{}, nil
}
func (noopBillingFacade) CancelSubscription(context.Context, int64, string, billing_models.CancelSubscriptionRequest) (billing_models.CancelSubscriptionResponse, error) {
	return billing_models.CancelSubscriptionResponse{}, nil
}
func (noopBillingFacade) ListInvoices(context.Context, int64, billing_models.ListInvoicesRequest) ([]billing_models.InvoiceRecord, error) {
	return nil, nil
}
func (noopBillingFacade) DownloadInvoicePDF(context.Context, int64, int64) (billing_models.InvoiceRecord, []byte, error) {
	return billing_models.InvoiceRecord{}, nil, nil
}
func (noopBillingFacade) AdminExportOSS(context.Context, billing_models.AdminExportRequest) (billing_models.AdminExportResponse, error) {
	return billing_models.AdminExportResponse{}, nil
}
func (noopBillingFacade) AdminExportEReporting(context.Context, billing_models.AdminExportRequest) (billing_models.AdminExportResponse, error) {
	return billing_models.AdminExportResponse{}, nil
}
func (noopBillingFacade) AdminRefundPayment(context.Context, int64, billing_models.AdminRefundRequest) (billing_models.RefundResult, error) {
	return billing_models.RefundResult{}, nil
}
func (noopBillingFacade) AdminUpsertVATRate(context.Context, billing_models.AdminUpsertVATRateRequest) (billing_models.VATRateRecord, error) {
	return billing_models.VATRateRecord{}, nil
}

type noopCommerceFacade struct{}

func (noopCommerceFacade) ListPublicPrices(context.Context, billing_models.ListPublicPricesRequest) (billing_models.ListPublicPricesResponse, error) {
	return billing_models.ListPublicPricesResponse{}, nil
}
func (noopCommerceFacade) ListUserPayments(context.Context, int64, billing_models.ListPaymentsRequest) (billing_models.ListPaymentsResponse, error) {
	return billing_models.ListPaymentsResponse{}, nil
}
func (noopCommerceFacade) DownloadUserCreditNotePDF(context.Context, int64, int64) ([]byte, string, error) {
	return nil, "", nil
}
func (noopCommerceFacade) AdminUpsertProduct(context.Context, int64, billing_models.AdminUpsertProductRequest) (billing_models.ProductRecord, error) {
	return billing_models.ProductRecord{}, nil
}
func (noopCommerceFacade) ListProducts(context.Context, billing_models.ListProductsRequest, bool) (billing_models.ListProductsResponse, error) {
	return billing_models.ListProductsResponse{}, nil
}
func (noopCommerceFacade) ListUserOrders(context.Context, int64, billing_models.ListOrdersRequest) (billing_models.ListOrdersResponse, error) {
	return billing_models.ListOrdersResponse{}, nil
}
func (noopCommerceFacade) ListAdminOrders(context.Context, int64, billing_models.ListOrdersRequest) (billing_models.ListOrdersResponse, error) {
	return billing_models.ListOrdersResponse{}, nil
}

type noopPriceCatalogFacade struct{}

func (noopPriceCatalogFacade) AdminCreatePrice(context.Context, int64, billing_models.AdminCreatePriceRequest) (billing_models.PriceRecord, error) {
	return billing_models.PriceRecord{}, nil
}
func (noopPriceCatalogFacade) AdminGetPrice(context.Context, int64, billing_models.AdminGetPriceRequest) (billing_models.AdminPriceResponse, error) {
	return billing_models.AdminPriceResponse{}, nil
}
func (noopPriceCatalogFacade) AdminUpdatePrice(context.Context, int64, billing_models.AdminUpdatePriceRequest) (billing_models.PriceRecord, error) {
	return billing_models.PriceRecord{}, nil
}
func (noopPriceCatalogFacade) AdminDeactivatePrice(context.Context, int64, billing_models.AdminDeactivatePriceRequest) (billing_models.PriceRecord, error) {
	return billing_models.PriceRecord{}, nil
}
func (noopPriceCatalogFacade) AdminListPrices(context.Context, int64, billing_models.AdminListPricesRequest) (billing_models.AdminListPricesResponse, error) {
	return billing_models.AdminListPricesResponse{}, nil
}

func TestHandlers_ErrorContractAndNoDoubleWrap(t *testing.T) {
	gin.SetMode(gin.TestMode)

	billing_handlers.SetBillingFacade(noopBillingFacade{})
	billing_handlers.SetBillingCommerceFacade(noopCommerceFacade{})
	billing_handlers.SetPriceCatalogFacade(noopPriceCatalogFacade{})
	t.Cleanup(func() {
		billing_handlers.SetBillingFacade(nil)
		billing_handlers.SetBillingCommerceFacade(nil)
		billing_handlers.SetPriceCatalogFacade(nil)
	})

	// Core billing handlers preserve pkg.GetUserIDFromContext errors without double-wrapping.
	directAuthHandlers := []struct {
		name        string
		method      string
		fn          gin.HandlerFunc
		expectsJSON bool
	}{
		{name: "QuoteHandler", method: http.MethodPost, fn: billing_handlers.QuoteHandler, expectsJSON: true},
		{name: "CreateCheckoutHandler", method: http.MethodPost, fn: billing_handlers.CreateCheckoutHandler, expectsJSON: true},
		{name: "GetEntitlementHandler", method: http.MethodGet, fn: billing_handlers.GetEntitlementHandler, expectsJSON: false},
		{name: "GetSubscriptionHandler", method: http.MethodGet, fn: billing_handlers.GetSubscriptionHandler, expectsJSON: false},
		{name: "CancelSubscriptionHandler", method: http.MethodPost, fn: billing_handlers.CancelSubscriptionHandler, expectsJSON: true},
		{name: "ListInvoicesHandler", method: http.MethodPost, fn: billing_handlers.ListInvoicesHandler, expectsJSON: true},
		{name: "DownloadInvoiceHandler", method: http.MethodPost, fn: billing_handlers.DownloadInvoiceHandler, expectsJSON: true},
		{name: "AdminOSSExportHandler", method: http.MethodPost, fn: billing_handlers.AdminOSSExportHandler, expectsJSON: true},
		{name: "AdminEReportingExportHandler", method: http.MethodPost, fn: billing_handlers.AdminEReportingExportHandler, expectsJSON: true},
		{name: "AdminRefundHandler", method: http.MethodPost, fn: billing_handlers.AdminRefundHandler, expectsJSON: true},
		{name: "AdminUpsertVATRateHandler", method: http.MethodPost, fn: billing_handlers.AdminUpsertVATRateHandler, expectsJSON: true},
	}

	for _, h := range directAuthHandlers {
		t.Run(h.name+"/missing_userID_returns_401_without_internal_leak", func(t *testing.T) {
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Set("trace_id", "trace-missing-uid")
			c.Request = httptest.NewRequest(h.method, "/test", bytes.NewBufferString(`{}`))
			c.Request.Header.Set("Content-Type", "application/json")

			h.fn(c)

			require.Equal(t, http.StatusUnauthorized, w.Code)
			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeUserIsNotIdentified, resp.Code)
			assert.Equal(t, "trace-missing-uid", resp.TraceID)
			assert.NotEmpty(t, resp.Error)
			assert.NotContains(t, resp.Error, "clé 'userID' introuvable")
		})

		t.Run(h.name+"/invalid_string_userID_preserves_400_CodeInvalidPayload", func(t *testing.T) {
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Set("trace_id", "trace-bad-uid")
			c.Set("userID", "not-a-number")
			c.Request = httptest.NewRequest(h.method, "/test", bytes.NewBufferString(`{}`))
			c.Request.Header.Set("Content-Type", "application/json")

			h.fn(c)

			require.Equal(t, http.StatusBadRequest, w.Code)
			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeInvalidPayload, resp.Code)
			assert.Equal(t, "trace-bad-uid", resp.TraceID)
			assert.NotContains(t, resp.Error, "strconv.ParseInt")
		})

		t.Run(h.name+"/corrupt_type_userID_preserves_401_CodeUnauthorized", func(t *testing.T) {
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Set("trace_id", "trace-corrupt-uid")
			c.Set("userID", struct{}{})
			c.Request = httptest.NewRequest(h.method, "/test", bytes.NewBufferString(`{}`))
			c.Request.Header.Set("Content-Type", "application/json")

			h.fn(c)

			require.Equal(t, http.StatusUnauthorized, w.Code)
			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeUnauthorized, resp.Code)
			assert.Equal(t, "trace-corrupt-uid", resp.TraceID)
			assert.NotContains(t, resp.Error, "struct {}")
		})

		if h.expectsJSON {
			t.Run(h.name+"/malformed_json_returns_400_without_internal_leak", func(t *testing.T) {
				w := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(w)
				c.Set("trace_id", "trace-bad-json")
				c.Set("userID", int64(42))
				c.Request = httptest.NewRequest(h.method, "/test", bytes.NewBufferString(`{malformed-json`))
				c.Request.Header.Set("Content-Type", "application/json")

				h.fn(c)

				require.Equal(t, http.StatusBadRequest, w.Code)
				var resp numan_error.PublicErrorResponse
				require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
				assert.Equal(t, numan_error.CodeInvalidPayload, resp.Code)
				assert.Equal(t, "trace-bad-json", resp.TraceID)
				assert.NotEmpty(t, resp.Error)
				assert.NotContains(t, resp.Error, "invalid character")
			})
		}
	}

	// Commerce and price catalog handlers normalize authentication failures to 401 CodeUnauthorized.
	normalizedAuthHandlers := []struct {
		name   string
		method string
		fn     gin.HandlerFunc
	}{
		{name: "ListPublicPricesHandler", method: http.MethodPost, fn: billing_handlers.ListPublicPricesHandler},
		{name: "ListPaymentsHandler", method: http.MethodPost, fn: billing_handlers.ListPaymentsHandler},
		{name: "DownloadCreditNoteHandler", method: http.MethodPost, fn: billing_handlers.DownloadCreditNoteHandler},
		{name: "ListPublicProductsHandler", method: http.MethodPost, fn: billing_handlers.ListPublicProductsHandler},
		{name: "ListUserOrdersHandler", method: http.MethodPost, fn: billing_handlers.ListUserOrdersHandler},
		{name: "AdminUpsertProductHandler", method: http.MethodPost, fn: billing_handlers.AdminUpsertProductHandler},
		{name: "AdminListProductsHandler", method: http.MethodPost, fn: billing_handlers.AdminListProductsHandler},
		{name: "AdminListOrdersHandler", method: http.MethodPost, fn: billing_handlers.AdminListOrdersHandler},
		{name: "AdminCreatePriceHandler", method: http.MethodPost, fn: billing_handlers.AdminCreatePriceHandler},
		{name: "AdminGetPriceHandler", method: http.MethodPost, fn: billing_handlers.AdminGetPriceHandler},
		{name: "AdminUpdatePriceHandler", method: http.MethodPut, fn: billing_handlers.AdminUpdatePriceHandler},
		{name: "AdminDeactivatePriceHandler", method: http.MethodPost, fn: billing_handlers.AdminDeactivatePriceHandler},
		{name: "AdminListPricesHandler", method: http.MethodPost, fn: billing_handlers.AdminListPricesHandler},
	}

	for _, h := range normalizedAuthHandlers {
		t.Run(h.name+"/missing_userID_returns_401_without_internal_leak", func(t *testing.T) {
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Set("trace_id", "trace-missing-uid")
			c.Request = httptest.NewRequest(h.method, "/test", bytes.NewBufferString(`{}`))
			c.Request.Header.Set("Content-Type", "application/json")

			h.fn(c)

			require.Equal(t, http.StatusUnauthorized, w.Code)
			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeUnauthorized, resp.Code)
			assert.Equal(t, "trace-missing-uid", resp.TraceID)
			assert.NotEmpty(t, resp.Error)
			assert.NotContains(t, resp.Error, "clé 'userID' introuvable")
		})

		t.Run(h.name+"/invalid_string_userID_returns_401_without_internal_leak", func(t *testing.T) {
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Set("trace_id", "trace-bad-uid")
			c.Set("userID", "not-a-number")
			c.Request = httptest.NewRequest(h.method, "/test", bytes.NewBufferString(`{}`))
			c.Request.Header.Set("Content-Type", "application/json")

			h.fn(c)

			require.Equal(t, http.StatusUnauthorized, w.Code)
			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeUnauthorized, resp.Code)
			assert.Equal(t, "trace-bad-uid", resp.TraceID)
			assert.NotContains(t, resp.Error, "strconv.ParseInt")
		})

		t.Run(h.name+"/corrupt_type_userID_returns_401_without_internal_leak", func(t *testing.T) {
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Set("trace_id", "trace-corrupt-uid")
			c.Set("userID", struct{}{})
			c.Request = httptest.NewRequest(h.method, "/test", bytes.NewBufferString(`{}`))
			c.Request.Header.Set("Content-Type", "application/json")

			h.fn(c)

			require.Equal(t, http.StatusUnauthorized, w.Code)
			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeUnauthorized, resp.Code)
			assert.Equal(t, "trace-corrupt-uid", resp.TraceID)
			assert.NotContains(t, resp.Error, "struct {}")
		})

		t.Run(h.name+"/malformed_json_returns_400_without_internal_leak", func(t *testing.T) {
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Set("trace_id", "trace-bad-json")
			c.Set("userID", int64(42))
			c.Request = httptest.NewRequest(h.method, "/test", bytes.NewBufferString(`{malformed-json`))
			c.Request.Header.Set("Content-Type", "application/json")

			h.fn(c)

			require.Equal(t, http.StatusBadRequest, w.Code)
			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeInvalidPayload, resp.Code)
			assert.Equal(t, "trace-bad-json", resp.TraceID)
			assert.NotEmpty(t, resp.Error)
			assert.NotContains(t, resp.Error, "invalid character")
		})
	}
}

func TestHandlers_UninitializedFacadeReturns503WithoutInternalLeak(t *testing.T) {
	gin.SetMode(gin.TestMode)

	billing_handlers.SetBillingFacade(nil)
	billing_handlers.SetBillingCommerceFacade(nil)
	billing_handlers.SetPriceCatalogFacade(nil)

	allHandlers := []struct {
		name   string
		method string
		fn     gin.HandlerFunc
	}{
		{name: "QuoteHandler", method: http.MethodPost, fn: billing_handlers.QuoteHandler},
		{name: "CreateCheckoutHandler", method: http.MethodPost, fn: billing_handlers.CreateCheckoutHandler},
		{name: "GetEntitlementHandler", method: http.MethodGet, fn: billing_handlers.GetEntitlementHandler},
		{name: "GetSubscriptionHandler", method: http.MethodGet, fn: billing_handlers.GetSubscriptionHandler},
		{name: "CancelSubscriptionHandler", method: http.MethodPost, fn: billing_handlers.CancelSubscriptionHandler},
		{name: "ListInvoicesHandler", method: http.MethodPost, fn: billing_handlers.ListInvoicesHandler},
		{name: "DownloadInvoiceHandler", method: http.MethodPost, fn: billing_handlers.DownloadInvoiceHandler},
		{name: "AdminOSSExportHandler", method: http.MethodPost, fn: billing_handlers.AdminOSSExportHandler},
		{name: "AdminEReportingExportHandler", method: http.MethodPost, fn: billing_handlers.AdminEReportingExportHandler},
		{name: "AdminRefundHandler", method: http.MethodPost, fn: billing_handlers.AdminRefundHandler},
		{name: "AdminUpsertVATRateHandler", method: http.MethodPost, fn: billing_handlers.AdminUpsertVATRateHandler},
		{name: "ListPublicPricesHandler", method: http.MethodPost, fn: billing_handlers.ListPublicPricesHandler},
		{name: "ListPaymentsHandler", method: http.MethodPost, fn: billing_handlers.ListPaymentsHandler},
		{name: "DownloadCreditNoteHandler", method: http.MethodPost, fn: billing_handlers.DownloadCreditNoteHandler},
		{name: "ListPublicProductsHandler", method: http.MethodPost, fn: billing_handlers.ListPublicProductsHandler},
		{name: "ListUserOrdersHandler", method: http.MethodPost, fn: billing_handlers.ListUserOrdersHandler},
		{name: "AdminUpsertProductHandler", method: http.MethodPost, fn: billing_handlers.AdminUpsertProductHandler},
		{name: "AdminListProductsHandler", method: http.MethodPost, fn: billing_handlers.AdminListProductsHandler},
		{name: "AdminListOrdersHandler", method: http.MethodPost, fn: billing_handlers.AdminListOrdersHandler},
		{name: "AdminCreatePriceHandler", method: http.MethodPost, fn: billing_handlers.AdminCreatePriceHandler},
		{name: "AdminGetPriceHandler", method: http.MethodPost, fn: billing_handlers.AdminGetPriceHandler},
		{name: "AdminUpdatePriceHandler", method: http.MethodPut, fn: billing_handlers.AdminUpdatePriceHandler},
		{name: "AdminDeactivatePriceHandler", method: http.MethodPost, fn: billing_handlers.AdminDeactivatePriceHandler},
		{name: "AdminListPricesHandler", method: http.MethodPost, fn: billing_handlers.AdminListPricesHandler},
	}

	for _, h := range allHandlers {
		t.Run(h.name+"/nil_facade_returns_503", func(t *testing.T) {
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Set("trace_id", "trace-nil-facade")
			c.Set("userID", int64(42))
			c.Request = httptest.NewRequest(h.method, "/test", bytes.NewBufferString(`{}`))
			c.Request.Header.Set("Content-Type", "application/json")

			h.fn(c)

			require.Equal(t, http.StatusServiceUnavailable, w.Code)
			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeServiceUnavailable, resp.Code)
			assert.Equal(t, "trace-nil-facade", resp.TraceID)
			assert.NotEmpty(t, resp.Error)
		})
	}
}
