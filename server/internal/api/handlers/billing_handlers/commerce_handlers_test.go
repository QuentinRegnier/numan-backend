package billing_handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/middleware"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/billing_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type mockCommerceFacade struct {
	lastUserID      int64
	lastAdminID     int64
	lastPublicView  *bool
	listPricesFn    func(ctx context.Context, req billing_models.ListPublicPricesRequest) (billing_models.ListPublicPricesResponse, error)
	listPaymentsFn  func(ctx context.Context, userID int64, req billing_models.ListPaymentsRequest) (billing_models.ListPaymentsResponse, error)
	downloadCNFn    func(ctx context.Context, userID, creditNoteID int64) ([]byte, string, error)
	upsertProductFn func(ctx context.Context, actorUserID int64, req billing_models.AdminUpsertProductRequest) (billing_models.ProductRecord, error)
	listProductsFn  func(ctx context.Context, req billing_models.ListProductsRequest, publicView bool) (billing_models.ListProductsResponse, error)
	listUserOrdFn   func(ctx context.Context, userID int64, req billing_models.ListOrdersRequest) (billing_models.ListOrdersResponse, error)
	listAdminOrdFn  func(ctx context.Context, actorUserID int64, req billing_models.ListOrdersRequest) (billing_models.ListOrdersResponse, error)
}

func (m *mockCommerceFacade) ListPublicPrices(ctx context.Context, req billing_models.ListPublicPricesRequest) (billing_models.ListPublicPricesResponse, error) {
	if m.listPricesFn != nil {
		return m.listPricesFn(ctx, req)
	}
	cur := strings.ToUpper(strings.TrimSpace(req.Currency))
	if cur == "" {
		cur = billing_models.CurrencyEUR
	}
	return billing_models.ListPublicPricesResponse{
		Currency:             cur,
		AllowOneOffPasses:    true,
		AllowAutoRenewToggle: true,
		Prices: []billing_models.PublicPriceItem{
			{
				PlanCode:         "plus_monthly",
				Tier:             billing_models.TierPlus,
				Mode:             billing_models.ModeRecurring,
				PeriodDays:       30,
				Currency:         cur,
				GrossAmountMinor: 999,
				Description:      "Numan Plus Monthly",
				AutoRenewDefault: true,
				AutoRenewToggle:  true,
			},
		},
	}, nil
}

func (m *mockCommerceFacade) ListUserPayments(ctx context.Context, userID int64, req billing_models.ListPaymentsRequest) (billing_models.ListPaymentsResponse, error) {
	m.lastUserID = userID
	if m.listPaymentsFn != nil {
		return m.listPaymentsFn(ctx, userID, req)
	}
	return billing_models.ListPaymentsResponse{
		Payments: []billing_models.UserPaymentHistoryItem{
			{
				PaymentID:           9001,
				Provider:            billing_models.ProviderGoCardless,
				Status:              billing_models.PayStatusSettled,
				Currency:            billing_models.CurrencyEUR,
				NetAmountMinor:      833,
				VATAmountMinor:      166,
				GrossAmountMinor:    999,
				VATRateBps:          2000,
				InvoiceDownloadable: true,
			},
		},
		Limit:  req.Limit,
		Offset: req.Offset,
	}, nil
}

func (m *mockCommerceFacade) DownloadUserCreditNotePDF(ctx context.Context, userID, creditNoteID int64) ([]byte, string, error) {
	m.lastUserID = userID
	if m.downloadCNFn != nil {
		return m.downloadCNFn(ctx, userID, creditNoteID)
	}
	return []byte("%PDF-1.4\n%credit-note-test\n%%EOF\n"), "AVO-2026-000001.pdf", nil
}

func (m *mockCommerceFacade) AdminUpsertProduct(ctx context.Context, actorUserID int64, req billing_models.AdminUpsertProductRequest) (billing_models.ProductRecord, error) {
	m.lastAdminID = actorUserID
	if m.upsertProductFn != nil {
		return m.upsertProductFn(ctx, actorUserID, req)
	}
	active := true
	if req.Active != nil {
		active = *req.Active
	}
	return billing_models.ProductRecord{
		ID:       uuid.NewString(),
		SKU:      strings.TrimSpace(req.SKU),
		Kind:     req.Kind,
		Name:     req.Name,
		PlanCode: req.PlanCode,
		Active:   active,
	}, nil
}

func (m *mockCommerceFacade) ListProducts(ctx context.Context, req billing_models.ListProductsRequest, publicView bool) (billing_models.ListProductsResponse, error) {
	pv := publicView
	m.lastPublicView = &pv
	if m.listProductsFn != nil {
		return m.listProductsFn(ctx, req, publicView)
	}
	return billing_models.ListProductsResponse{
		Products: []billing_models.ProductRecord{
			{
				ID:     uuid.NewString(),
				SKU:    "PASS_WEEKEND_01",
				Kind:   billing_models.ProductKindPass,
				Name:   "Weekend Pass",
				Active: true,
			},
		},
		Limit:  req.Limit,
		Offset: req.Offset,
	}, nil
}

func (m *mockCommerceFacade) ListUserOrders(ctx context.Context, userID int64, req billing_models.ListOrdersRequest) (billing_models.ListOrdersResponse, error) {
	m.lastUserID = userID
	if m.listUserOrdFn != nil {
		return m.listUserOrdFn(ctx, userID, req)
	}
	uid := userID
	return billing_models.ListOrdersResponse{
		Orders: []billing_models.OrderRecord{
			{
				ID:               301,
				OrderNumber:      "ORD-2026-000301",
				UserID:           &uid,
				Status:           billing_models.OrderStatusPaid,
				Currency:         billing_models.CurrencyEUR,
				GrossAmountMinor: 999,
			},
		},
		Limit:  req.Limit,
		Offset: req.Offset,
	}, nil
}

func (m *mockCommerceFacade) ListAdminOrders(ctx context.Context, actorUserID int64, req billing_models.ListOrdersRequest) (billing_models.ListOrdersResponse, error) {
	m.lastAdminID = actorUserID
	if m.listAdminOrdFn != nil {
		return m.listAdminOrdFn(ctx, actorUserID, req)
	}
	return billing_models.ListOrdersResponse{
		Orders: []billing_models.OrderRecord{
			{
				ID:               302,
				OrderNumber:      "ORD-2026-000302",
				Status:           billing_models.OrderStatusFulfilled,
				Currency:         billing_models.CurrencyEUR,
				GrossAmountMinor: 1999,
			},
		},
		Limit:  req.Limit,
		Offset: req.Offset,
	}, nil
}

// combinedMockFacade implements both BillingFacade and BillingCommerceFacade to test fallback resolution.
type combinedMockFacade struct {
	mockBillingFacade
	mockCommerceFacade
}

func setupCommerceTestRouter(userID any, traceID string) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(func(c *gin.Context) {
		if userID != nil {
			c.Set("userID", userID)
		}
		if traceID != "" {
			c.Set("trace_id", traceID)
		}
		c.Next()
	})
	r.POST("/billing/prices/list", ListPublicPricesHandler)
	r.POST("/billing/products/list", ListPublicProductsHandler)
	r.POST("/billing/payments/list", ListPaymentsHandler)
	r.POST("/billing/orders/list", ListUserOrdersHandler)
	r.POST("/billing/credit-notes/download", DownloadCreditNoteHandler)
	r.POST("/admin/billing/products/set", AdminUpsertProductHandler)
	r.POST("/admin/billing/products/list", AdminListProductsHandler)
	r.POST("/admin/billing/orders/list", AdminListOrdersHandler)
	return r
}

func TestCommerceHandlers_FailClosedAndFacadeFallback(t *testing.T) {
	SetBillingFacade(nil)
	SetBillingCommerceFacade(nil)
	t.Cleanup(func() {
		SetBillingFacade(nil)
		SetBillingCommerceFacade(nil)
	})

	endpoints := []struct {
		path string
		body string
	}{
		{"/billing/prices/list", `{}`},
		{"/billing/products/list", `{}`},
		{"/billing/payments/list", `{}`},
		{"/billing/orders/list", `{}`},
		{"/billing/credit-notes/download", `{"credit_note_id":1}`},
		{"/admin/billing/products/set", `{"sku":"SKU1","kind":"pass","name":"Pass"}`},
		{"/admin/billing/products/list", `{}`},
		{"/admin/billing/orders/list", `{}`},
	}

	router := setupCommerceTestRouter(int64(42), "trace-commerce-503")
	for _, ep := range endpoints {
		t.Run("uninitialized_503_"+ep.path, func(t *testing.T) {
			w := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, ep.path, bytes.NewBufferString(ep.body))
			req.Header.Set("Content-Type", "application/json")
			router.ServeHTTP(w, req)

			require.Equal(t, http.StatusServiceUnavailable, w.Code)
			var resp numan_error.PublicErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, numan_error.CodeServiceUnavailable, resp.Code)
			assert.Equal(t, "trace-commerce-503", resp.TraceID)
		})
	}

	t.Run("falls_back_to_billing_facade_when_commerce_facade_nil", func(t *testing.T) {
		SetBillingCommerceFacade(nil)
		SetBillingFacade(&combinedMockFacade{})

		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/billing/prices/list", bytes.NewBufferString(`{"currency":"GBP"}`))
		req.Header.Set("Content-Type", "application/json")
		router.ServeHTTP(w, req)

		require.Equal(t, http.StatusOK, w.Code)
		var out billing_models.ListPublicPricesResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		assert.Equal(t, billing_models.CurrencyGBP, out.Currency)
	})
}

func TestCommerceHandlers_Unauthenticated401AcrossAll8Routes(t *testing.T) {
	SetBillingCommerceFacade(&mockCommerceFacade{})
	t.Cleanup(func() { SetBillingCommerceFacade(nil) })

	paths := []string{
		"/billing/prices/list",
		"/billing/products/list",
		"/billing/payments/list",
		"/billing/orders/list",
		"/billing/credit-notes/download",
		"/admin/billing/products/set",
		"/admin/billing/products/list",
		"/admin/billing/orders/list",
	}

	cases := []struct {
		name   string
		userID any
	}{
		{"missing_userID", nil},
		{"corrupt_userID_type", struct{}{}},
		{"invalid_string_userID", "not-an-int"},
	}

	for _, tc := range cases {
		router := setupCommerceTestRouter(tc.userID, "trace-auth-401")
		for _, p := range paths {
			t.Run(tc.name+"_"+p, func(t *testing.T) {
				w := httptest.NewRecorder()
				req := httptest.NewRequest(http.MethodPost, p, bytes.NewBufferString(`{}`))
				req.Header.Set("Content-Type", "application/json")
				router.ServeHTTP(w, req)

				require.Equal(t, http.StatusUnauthorized, w.Code)
				var resp numan_error.PublicErrorResponse
				require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
				assert.Equal(t, numan_error.CodeUnauthorized, resp.Code)
				assert.Equal(t, "trace-auth-401", resp.TraceID)
				assert.NotContains(t, resp.Error, "strconv")
			})
		}
	}

	t.Run("admin_zero_userID_returns_401", func(t *testing.T) {
		router := setupCommerceTestRouter(int64(0), "trace-admin-zero")
		for _, p := range []string{"/admin/billing/products/set", "/admin/billing/products/list", "/admin/billing/orders/list"} {
			w := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, p, bytes.NewBufferString(`{}`))
			req.Header.Set("Content-Type", "application/json")
			router.ServeHTTP(w, req)
			require.Equal(t, http.StatusUnauthorized, w.Code)
		}
	})
}

func TestCommerceHandlers_HappyPathsValidationAndErrors(t *testing.T) {
	t.Cleanup(func() { SetBillingCommerceFacade(nil) })

	t.Run("POST /billing/prices/list nominal (JSON + empty body) & validation 400", func(t *testing.T) {
		SetBillingCommerceFacade(&mockCommerceFacade{})
		router := setupCommerceTestRouter(int64(42), "trace-prices")

		// Nominal with currency
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/billing/prices/list", bytes.NewBufferString(`{"currency":"CHF"}`))
		req.Header.Set("Content-Type", "application/json")
		router.ServeHTTP(w, req)
		require.Equal(t, http.StatusOK, w.Code)
		var out billing_models.ListPublicPricesResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		assert.Equal(t, billing_models.CurrencyCHF, out.Currency)
		require.Len(t, out.Prices, 1)

		// Empty body accepted (io.EOF)
		wEmpty := httptest.NewRecorder()
		router.ServeHTTP(wEmpty, httptest.NewRequest(http.MethodPost, "/billing/prices/list", nil))
		require.Equal(t, http.StatusOK, wEmpty.Code)

		// Invalid currency -> 400
		wVal := httptest.NewRecorder()
		router.ServeHTTP(wVal, httptest.NewRequest(http.MethodPost, "/billing/prices/list", bytes.NewBufferString(`{"currency":"USD"}`)))
		require.Equal(t, http.StatusBadRequest, wVal.Code)
		assert.Contains(t, wVal.Body.String(), numan_error.CodeInvalidPayload)

		// Malformed JSON -> 400
		wJSON := httptest.NewRecorder()
		router.ServeHTTP(wJSON, httptest.NewRequest(http.MethodPost, "/billing/prices/list", bytes.NewBufferString(`{bad`)))
		require.Equal(t, http.StatusBadRequest, wJSON.Code)
	})

	t.Run("POST /billing/payments/list nominal, validation 400, service 500 without leak", func(t *testing.T) {
		mock := &mockCommerceFacade{}
		SetBillingCommerceFacade(mock)
		router := setupCommerceTestRouter(int64(77), "trace-payments")

		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/billing/payments/list", bytes.NewBufferString(`{"limit":10,"offset":5}`)))
		require.Equal(t, http.StatusOK, w.Code)
		assert.Equal(t, int64(77), mock.lastUserID)
		var out billing_models.ListPaymentsResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		assert.Equal(t, 10, out.Limit)
		assert.Equal(t, 5, out.Offset)
		require.Len(t, out.Payments, 1)

		// Empty body accepted
		wEmpty := httptest.NewRecorder()
		router.ServeHTTP(wEmpty, httptest.NewRequest(http.MethodPost, "/billing/payments/list", nil))
		require.Equal(t, http.StatusOK, wEmpty.Code)

		// Limit > 100 -> 400
		wVal := httptest.NewRecorder()
		router.ServeHTTP(wVal, httptest.NewRequest(http.MethodPost, "/billing/payments/list", bytes.NewBufferString(`{"limit":101}`)))
		require.Equal(t, http.StatusBadRequest, wVal.Code)

		// Malformed JSON -> 400
		wJSON := httptest.NewRecorder()
		router.ServeHTTP(wJSON, httptest.NewRequest(http.MethodPost, "/billing/payments/list", bytes.NewBufferString(`{broken`)))
		require.Equal(t, http.StatusBadRequest, wJSON.Code)

		// Service raw error -> 500 without leak
		mock.listPaymentsFn = func(context.Context, int64, billing_models.ListPaymentsRequest) (billing_models.ListPaymentsResponse, error) {
			return billing_models.ListPaymentsResponse{}, numan_error.New("pgx: secret_dsn=postgres://admin:pwd@db")
		}
		wErr := httptest.NewRecorder()
		router.ServeHTTP(wErr, httptest.NewRequest(http.MethodPost, "/billing/payments/list", bytes.NewBufferString(`{}`)))
		require.Equal(t, http.StatusInternalServerError, wErr.Code)
		assert.NotContains(t, wErr.Body.String(), "secret_dsn")
	})

	t.Run("POST /billing/credit-notes/download returns PDF with security headers, validation 400, 403/404/503", func(t *testing.T) {
		mock := &mockCommerceFacade{}
		SetBillingCommerceFacade(mock)
		router := setupCommerceTestRouter(int64(88), "trace-cn")

		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/billing/credit-notes/download", bytes.NewBufferString(`{"credit_note_id":123}`)))
		require.Equal(t, http.StatusOK, w.Code)
		assert.Equal(t, int64(88), mock.lastUserID)
		assert.Equal(t, "application/pdf", w.Header().Get("Content-Type"))
		assert.Equal(t, `attachment; filename="AVO-2026-000001.pdf"`, w.Header().Get("Content-Disposition"))
		assert.Equal(t, "nosniff", w.Header().Get("X-Content-Type-Options"))
		assert.Equal(t, "private, no-store", w.Header().Get("Cache-Control"))
		assert.True(t, strings.HasPrefix(w.Body.String(), "%PDF-1.4"))

		// Invalid credit_note_id <= 0 -> 400
		wVal := httptest.NewRecorder()
		router.ServeHTTP(wVal, httptest.NewRequest(http.MethodPost, "/billing/credit-notes/download", bytes.NewBufferString(`{"credit_note_id":0}`)))
		require.Equal(t, http.StatusBadRequest, wVal.Code)

		// Malformed JSON -> 400
		wJSON := httptest.NewRecorder()
		router.ServeHTTP(wJSON, httptest.NewRequest(http.MethodPost, "/billing/credit-notes/download", bytes.NewBufferString(`{bad`)))
		require.Equal(t, http.StatusBadRequest, wJSON.Code)

		// 403 Forbidden
		mock.downloadCNFn = func(context.Context, int64, int64) ([]byte, string, error) {
			return nil, "", numan_error.NewForbidden(numan_error.CodeForbidden, "Access denied.", nil)
		}
		w403 := httptest.NewRecorder()
		router.ServeHTTP(w403, httptest.NewRequest(http.MethodPost, "/billing/credit-notes/download", bytes.NewBufferString(`{"credit_note_id":123}`)))
		require.Equal(t, http.StatusForbidden, w403.Code)

		// 404 Not Found
		mock.downloadCNFn = func(context.Context, int64, int64) ([]byte, string, error) {
			return nil, "", numan_error.NewNotFound(numan_error.CodeNotFound, "Credit note not found.", nil)
		}
		w404 := httptest.NewRecorder()
		router.ServeHTTP(w404, httptest.NewRequest(http.MethodPost, "/billing/credit-notes/download", bytes.NewBufferString(`{"credit_note_id":123}`)))
		require.Equal(t, http.StatusNotFound, w404.Code)

		// 503 Vault unavailable
		mock.downloadCNFn = func(context.Context, int64, int64) ([]byte, string, error) {
			return nil, "", numan_error.NewAppError(http.StatusServiceUnavailable, numan_error.CodeBillingVaultError, "Vault unavailable.", nil)
		}
		w503 := httptest.NewRecorder()
		router.ServeHTTP(w503, httptest.NewRequest(http.MethodPost, "/billing/credit-notes/download", bytes.NewBufferString(`{"credit_note_id":123}`)))
		require.Equal(t, http.StatusServiceUnavailable, w503.Code)
	})

	t.Run("POST /billing/products/list nominal (publicView=true), empty body & validation 400", func(t *testing.T) {
		mock := &mockCommerceFacade{}
		SetBillingCommerceFacade(mock)
		router := setupCommerceTestRouter(int64(42), "trace-pub-prod")

		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/billing/products/list", bytes.NewBufferString(`{"kind":"pass","limit":20}`)))
		require.Equal(t, http.StatusOK, w.Code)
		require.NotNil(t, mock.lastPublicView)
		assert.True(t, *mock.lastPublicView)

		wEmpty := httptest.NewRecorder()
		router.ServeHTTP(wEmpty, httptest.NewRequest(http.MethodPost, "/billing/products/list", nil))
		require.Equal(t, http.StatusOK, wEmpty.Code)

		wVal := httptest.NewRecorder()
		router.ServeHTTP(wVal, httptest.NewRequest(http.MethodPost, "/billing/products/list", bytes.NewBufferString(`{"kind":"invalid_kind"}`)))
		require.Equal(t, http.StatusBadRequest, wVal.Code)

		wJSON := httptest.NewRecorder()
		router.ServeHTTP(wJSON, httptest.NewRequest(http.MethodPost, "/billing/products/list", bytes.NewBufferString(`{bad`)))
		require.Equal(t, http.StatusBadRequest, wJSON.Code)
	})

	t.Run("POST /billing/orders/list nominal, empty body, validation 400 & service error", func(t *testing.T) {
		mock := &mockCommerceFacade{}
		SetBillingCommerceFacade(mock)
		router := setupCommerceTestRouter(int64(55), "trace-user-orders")

		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/billing/orders/list", bytes.NewBufferString(`{"limit":15,"offset":0}`)))
		require.Equal(t, http.StatusOK, w.Code)
		assert.Equal(t, int64(55), mock.lastUserID)

		wEmpty := httptest.NewRecorder()
		router.ServeHTTP(wEmpty, httptest.NewRequest(http.MethodPost, "/billing/orders/list", nil))
		require.Equal(t, http.StatusOK, wEmpty.Code)

		wVal := httptest.NewRecorder()
		router.ServeHTTP(wVal, httptest.NewRequest(http.MethodPost, "/billing/orders/list", bytes.NewBufferString(`{"offset":-1}`)))
		require.Equal(t, http.StatusBadRequest, wVal.Code)

		wJSON := httptest.NewRecorder()
		router.ServeHTTP(wJSON, httptest.NewRequest(http.MethodPost, "/billing/orders/list", bytes.NewBufferString(`{bad`)))
		require.Equal(t, http.StatusBadRequest, wJSON.Code)

		mock.listUserOrdFn = func(context.Context, int64, billing_models.ListOrdersRequest) (billing_models.ListOrdersResponse, error) {
			return billing_models.ListOrdersResponse{}, numan_error.NewInternal(numan_error.New("db timeout"))
		}
		w500 := httptest.NewRecorder()
		router.ServeHTTP(w500, httptest.NewRequest(http.MethodPost, "/billing/orders/list", bytes.NewBufferString(`{}`)))
		require.Equal(t, http.StatusInternalServerError, w500.Code)
	})

	t.Run("Admin commerce handlers (/admin/billing/products/set, /products/list, /orders/list)", func(t *testing.T) {
		mock := &mockCommerceFacade{}
		SetBillingCommerceFacade(mock)
		router := setupCommerceTestRouter(int64(9001), "trace-admin-commerce")

		// Upsert product nominal
		wSet := httptest.NewRecorder()
		router.ServeHTTP(wSet, httptest.NewRequest(http.MethodPost, "/admin/billing/products/set", bytes.NewBufferString(`{"sku":"PASS_GOLD","kind":"pass","name":"Gold Pass","active":true}`)))
		require.Equal(t, http.StatusOK, wSet.Code)
		assert.Equal(t, int64(9001), mock.lastAdminID)
		var prod billing_models.ProductRecord
		require.NoError(t, json.Unmarshal(wSet.Body.Bytes(), &prod))
		assert.Equal(t, "PASS_GOLD", prod.SKU)

		// Upsert product validation 400 & malformed JSON
		wSetVal := httptest.NewRecorder()
		router.ServeHTTP(wSetVal, httptest.NewRequest(http.MethodPost, "/admin/billing/products/set", bytes.NewBufferString(`{"sku":"","kind":"pass","name":"Gold"}`)))
		require.Equal(t, http.StatusBadRequest, wSetVal.Code)

		wSetJSON := httptest.NewRecorder()
		router.ServeHTTP(wSetJSON, httptest.NewRequest(http.MethodPost, "/admin/billing/products/set", bytes.NewBufferString(`{bad`)))
		require.Equal(t, http.StatusBadRequest, wSetJSON.Code)

		// Admin list products (publicView=false)
		wListProd := httptest.NewRecorder()
		router.ServeHTTP(wListProd, httptest.NewRequest(http.MethodPost, "/admin/billing/products/list", bytes.NewBufferString(`{"kind":"bundle","limit":25}`)))
		require.Equal(t, http.StatusOK, wListProd.Code)
		require.NotNil(t, mock.lastPublicView)
		assert.False(t, *mock.lastPublicView)

		// Admin list products validation 400 & malformed JSON
		wListProdVal := httptest.NewRecorder()
		router.ServeHTTP(wListProdVal, httptest.NewRequest(http.MethodPost, "/admin/billing/products/list", bytes.NewBufferString(`{"limit":500}`)))
		require.Equal(t, http.StatusBadRequest, wListProdVal.Code)

		wListProdJSON := httptest.NewRecorder()
		router.ServeHTTP(wListProdJSON, httptest.NewRequest(http.MethodPost, "/admin/billing/products/list", bytes.NewBufferString(`{bad`)))
		require.Equal(t, http.StatusBadRequest, wListProdJSON.Code)

		// Admin list orders nominal + empty body + validation 400 + 403/500
		wOrd := httptest.NewRecorder()
		router.ServeHTTP(wOrd, httptest.NewRequest(http.MethodPost, "/admin/billing/orders/list", bytes.NewBufferString(`{"limit":50,"offset":10}`)))
		require.Equal(t, http.StatusOK, wOrd.Code)
		assert.Equal(t, int64(9001), mock.lastAdminID)

		wOrdEmpty := httptest.NewRecorder()
		router.ServeHTTP(wOrdEmpty, httptest.NewRequest(http.MethodPost, "/admin/billing/orders/list", nil))
		require.Equal(t, http.StatusOK, wOrdEmpty.Code)

		wOrdVal := httptest.NewRecorder()
		router.ServeHTTP(wOrdVal, httptest.NewRequest(http.MethodPost, "/admin/billing/orders/list", bytes.NewBufferString(`{"limit":200}`)))
		require.Equal(t, http.StatusBadRequest, wOrdVal.Code)

		wOrdJSON := httptest.NewRecorder()
		router.ServeHTTP(wOrdJSON, httptest.NewRequest(http.MethodPost, "/admin/billing/orders/list", bytes.NewBufferString(`{bad`)))
		require.Equal(t, http.StatusBadRequest, wOrdJSON.Code)

		mock.listAdminOrdFn = func(context.Context, int64, billing_models.ListOrdersRequest) (billing_models.ListOrdersResponse, error) {
			return billing_models.ListOrdersResponse{}, numan_error.NewForbidden(numan_error.CodeForbidden, "Admin permission required.", nil)
		}
		wOrd403 := httptest.NewRecorder()
		router.ServeHTTP(wOrd403, httptest.NewRequest(http.MethodPost, "/admin/billing/orders/list", bytes.NewBufferString(`{}`)))
		require.Equal(t, http.StatusForbidden, wOrd403.Code)
	})
}

func TestCommerceHandlers_AdminGuardIntegration_404StealthAnd403Forbidden(t *testing.T) {
	_ = test.SetupTestRedis(t)
	SetBillingCommerceFacade(&mockCommerceFacade{})
	t.Cleanup(func() { SetBillingCommerceFacade(nil) })

	ctx := context.Background()
	require.NoError(t, cache_service.UpdateUserLiteInSpeedCache(ctx, lite_models.UserLiteRequest{
		ID:       2001,
		Username: "regular_user",
		Grade:    0,
	}))
	require.NoError(t, cache_service.UpdateUserLiteInSpeedCache(ctx, lite_models.UserLiteRequest{
		ID:       2002,
		Username: "admin_user",
		Grade:    variables.UserGradeAdmin,
	}))

	gin.SetMode(gin.TestMode)
	buildAdminRouter := func(userID int64) *gin.Engine {
		r := gin.New()
		r.Use(func(c *gin.Context) {
			c.Set("userID", userID)
			c.Set("trace_id", "trace-admin-guard")
			c.Next()
		})
		admin := r.Group("/admin", middleware.AdminGuard())
		admin.POST("/billing/products/list", AdminListProductsHandler)
		return r
	}

	// Non-WireGuard IP -> 404 stealth
	wStealth := httptest.NewRecorder()
	reqStealth := httptest.NewRequest(http.MethodPost, "/admin/billing/products/list", bytes.NewBufferString(`{}`))
	reqStealth.RemoteAddr = "203.0.113.50:12345"
	buildAdminRouter(2002).ServeHTTP(wStealth, reqStealth)
	require.Equal(t, http.StatusNotFound, wStealth.Code)
	assert.Contains(t, wStealth.Body.String(), numan_error.CodeNotFound)

	// WireGuard IP + non-admin user -> 403 Forbidden
	w403 := httptest.NewRecorder()
	req403 := httptest.NewRequest(http.MethodPost, "/admin/billing/products/list", bytes.NewBufferString(`{}`))
	req403.RemoteAddr = "10.8.0.5:12345"
	buildAdminRouter(2001).ServeHTTP(w403, req403)
	require.Equal(t, http.StatusForbidden, w403.Code)
	assert.Contains(t, w403.Body.String(), numan_error.CodeForbidden)

	// WireGuard IP + admin user -> 200 OK
	w200 := httptest.NewRecorder()
	req200 := httptest.NewRequest(http.MethodPost, "/admin/billing/products/list", bytes.NewBufferString(`{}`))
	req200.RemoteAddr = "10.8.0.5:12345"
	buildAdminRouter(2002).ServeHTTP(w200, req200)
	require.Equal(t, http.StatusOK, w200.Code)
}
