package billing_handlers

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/billing_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/compliance_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type mockBillingFacade struct {
	quoteFn       func(ctx context.Context, userID int64, ipCountry string, req billing_models.QuoteRequest) (billing_models.QuoteResponse, error)
	checkoutFn    func(ctx context.Context, userID int64, ipCountry, ipHash, uaHash, userEmail string, req billing_models.CreateCheckoutRequest) (billing_models.CreateCheckoutResponse, error)
	entitlementFn func(ctx context.Context, userID int64) (billing_models.EntitlementView, error)
	subFn         func(ctx context.Context, userID int64) (billing_models.SubscriptionRecord, error)
	cancelFn      func(ctx context.Context, userID int64, userEmail string, req billing_models.CancelSubscriptionRequest) (billing_models.CancelSubscriptionResponse, error)
	listInvFn     func(ctx context.Context, userID int64, req billing_models.ListInvoicesRequest) ([]billing_models.InvoiceRecord, error)
	downloadInvFn func(ctx context.Context, userID int64, invoiceID int64) (billing_models.InvoiceRecord, []byte, error)
	ossExportFn   func(ctx context.Context, req billing_models.AdminExportRequest) (billing_models.AdminExportResponse, error)
	eRepExportFn  func(ctx context.Context, req billing_models.AdminExportRequest) (billing_models.AdminExportResponse, error)
	refundFn      func(ctx context.Context, req billing_models.AdminRefundRequest) (billing_models.RefundResult, error)
	vatUpsertFn   func(ctx context.Context, req billing_models.AdminUpsertVATRateRequest) (billing_models.VATRateRecord, error)
}

func (m *mockBillingFacade) GetQuote(ctx context.Context, userID int64, ipCountry string, req billing_models.QuoteRequest) (billing_models.QuoteResponse, error) {
	if m.quoteFn != nil {
		return m.quoteFn(ctx, userID, ipCountry, req)
	}
	return billing_models.QuoteResponse{PlanCode: req.PlanCode, Currency: req.Currency, GrossAmountMinor: 999, TaxCountryCode: ipCountry}, nil
}

func (m *mockBillingFacade) CreateCheckout(ctx context.Context, userID int64, ipCountry, ipHash, uaHash, userEmail string, req billing_models.CreateCheckoutRequest) (billing_models.CreateCheckoutResponse, error) {
	if m.checkoutFn != nil {
		return m.checkoutFn(ctx, userID, ipCountry, ipHash, uaHash, userEmail, req)
	}
	return billing_models.CreateCheckoutResponse{
		CheckoutID:  101,
		Provider:    billing_models.ProviderGoCardless,
		RedirectURL: "https://pay.gocardless.com/flow/test",
		ExpiresAtMs: 1800000000000,
	}, nil
}

func (m *mockBillingFacade) GetEntitlement(ctx context.Context, userID int64) (billing_models.EntitlementView, error) {
	if m.entitlementFn != nil {
		return m.entitlementFn(ctx, userID)
	}
	return billing_models.EntitlementView{UserID: userID, Tier: billing_models.TierPlus, Status: billing_models.SubStatusActive, CacheVersion: 2}, nil
}

func (m *mockBillingFacade) GetSubscription(ctx context.Context, userID int64) (billing_models.SubscriptionRecord, error) {
	if m.subFn != nil {
		return m.subFn(ctx, userID)
	}
	uid := userID
	return billing_models.SubscriptionRecord{ID: 77, UserID: &uid, Tier: billing_models.TierPlus, Status: billing_models.SubStatusActive}, nil
}

func (m *mockBillingFacade) CancelSubscription(ctx context.Context, userID int64, userEmail string, req billing_models.CancelSubscriptionRequest) (billing_models.CancelSubscriptionResponse, error) {
	if m.cancelFn != nil {
		return m.cancelFn(ctx, userID, userEmail, req)
	}
	return billing_models.CancelSubscriptionResponse{
		SubscriptionID:    req.SubscriptionID,
		Status:            billing_models.SubStatusCancelledAtPeriodEnd,
		CancelAtPeriodEnd: !req.Immediate,
	}, nil
}

func (m *mockBillingFacade) ListInvoices(ctx context.Context, userID int64, req billing_models.ListInvoicesRequest) ([]billing_models.InvoiceRecord, error) {
	if m.listInvFn != nil {
		return m.listInvFn(ctx, userID, req)
	}
	return []billing_models.InvoiceRecord{{ID: 501, InvoiceNumber: "FAC-2026-000001", Currency: billing_models.CurrencyEUR, GrossAmountMinor: 999}}, nil
}

func (m *mockBillingFacade) DownloadInvoicePDF(ctx context.Context, userID int64, invoiceID int64) (billing_models.InvoiceRecord, []byte, error) {
	if m.downloadInvFn != nil {
		return m.downloadInvFn(ctx, userID, invoiceID)
	}
	pdf := []byte("%PDF-1.4\n%numan-test-invoice\n%%EOF\n")
	sum := sha256.Sum256(pdf)
	return billing_models.InvoiceRecord{
		ID:            invoiceID,
		InvoiceNumber: "FAC-2026-000001",
		PDFSHA256:     hex.EncodeToString(sum[:]),
	}, pdf, nil
}

func (m *mockBillingFacade) AdminExportOSS(ctx context.Context, req billing_models.AdminExportRequest) (billing_models.AdminExportResponse, error) {
	if m.ossExportFn != nil {
		return m.ossExportFn(ctx, req)
	}
	return billing_models.AdminExportResponse{ExportType: "oss", Year: req.Year, Quarter: req.Quarter, RowCount: 1}, nil
}

func (m *mockBillingFacade) AdminExportEReporting(ctx context.Context, req billing_models.AdminExportRequest) (billing_models.AdminExportResponse, error) {
	if m.eRepExportFn != nil {
		return m.eRepExportFn(ctx, req)
	}
	return billing_models.AdminExportResponse{ExportType: "ereporting", Year: req.Year, Quarter: req.Quarter, RowCount: 2}, nil
}

func (m *mockBillingFacade) AdminRefundPayment(ctx context.Context, _ int64, req billing_models.AdminRefundRequest) (billing_models.RefundResult, error) {
	if m.refundFn != nil {
		return m.refundFn(ctx, req)
	}
	return billing_models.RefundResult{Version: billing_models.ContractVersionV1, Provider: billing_models.ProviderMollie, ExternalRefundRef: "re_123", Status: "refunded"}, nil
}

func (m *mockBillingFacade) AdminUpsertVATRate(ctx context.Context, req billing_models.AdminUpsertVATRateRequest) (billing_models.VATRateRecord, error) {
	if m.vatUpsertFn != nil {
		return m.vatUpsertFn(ctx, req)
	}
	return billing_models.VATRateRecord{ID: 12, CountryCode: strings.ToUpper(req.CountryCode), RateBps: req.RateBps, RateType: req.RateType}, nil
}

func setupBillingTestRouter(userID int64, email string, meta *compliance_models.ClientMeta) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(func(c *gin.Context) {
		if userID > 0 {
			c.Set("userID", userID)
		}
		if email != "" {
			c.Set("userEmail", email)
		}
		if meta != nil {
			c.Request = c.Request.WithContext(compliance_models.WithClientMeta(c.Request.Context(), *meta))
		}
		c.Next()
	})
	r.POST("/billing/quote", QuoteHandler)
	r.POST("/billing/checkout", CreateCheckoutHandler)
	r.GET("/billing/entitlement", GetEntitlementHandler)
	r.GET("/billing/subscription", GetSubscriptionHandler)
	r.POST("/billing/subscription/cancel", CancelSubscriptionHandler)
	r.POST("/billing/invoices/list", ListInvoicesHandler)
	r.POST("/billing/invoices/download", DownloadInvoiceHandler)
	r.POST("/admin/billing/exports/oss", AdminOSSExportHandler)
	r.POST("/admin/billing/exports/ereporting", AdminEReportingExportHandler)
	r.POST("/admin/billing/refund", AdminRefundHandler)
	r.POST("/admin/billing/vat-rates/set", AdminUpsertVATRateHandler)
	return r
}

func TestBillingHandlers_FailClosedWhenUninitialized(t *testing.T) {
	SetBillingFacade(nil)
	t.Cleanup(func() { SetBillingFacade(nil) })

	w := httptest.NewRecorder()
	setupBillingTestRouter(42, "", nil).ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/billing/entitlement", nil))
	require.Equal(t, http.StatusServiceUnavailable, w.Code)
	assert.Contains(t, w.Body.String(), numan_error.CodeServiceUnavailable)
}

func TestBillingHandlers_Unauthenticated401AcrossAllEndpoints(t *testing.T) {
	SetBillingFacade(&mockBillingFacade{})
	t.Cleanup(func() { SetBillingFacade(nil) })

	endpoints := []struct {
		method string
		path   string
	}{
		{http.MethodPost, "/billing/quote"},
		{http.MethodPost, "/billing/checkout"},
		{http.MethodGet, "/billing/entitlement"},
		{http.MethodGet, "/billing/subscription"},
		{http.MethodPost, "/billing/subscription/cancel"},
		{http.MethodPost, "/billing/invoices/list"},
		{http.MethodPost, "/billing/invoices/download"},
		{http.MethodPost, "/admin/billing/exports/oss"},
		{http.MethodPost, "/admin/billing/exports/ereporting"},
		{http.MethodPost, "/admin/billing/refund"},
		{http.MethodPost, "/admin/billing/vat-rates/set"},
	}

	router := setupBillingTestRouter(0, "", nil)
	for _, ep := range endpoints {
		t.Run(ep.method+"_"+ep.path, func(t *testing.T) {
			w := httptest.NewRecorder()
			req := httptest.NewRequest(ep.method, ep.path, bytes.NewBufferString(`{}`))
			req.Header.Set("Content-Type", "application/json")
			router.ServeHTTP(w, req)
			assert.Equal(t, http.StatusUnauthorized, w.Code)
		})
	}
}

func TestBillingHandlers_HappyPathsAndSecurityContracts(t *testing.T) {
	t.Cleanup(func() { SetBillingFacade(nil) })

	t.Run("POST /billing/quote forwards CF-IPCountry and passes empty when missing", func(t *testing.T) {
		var capturedCountries []string
		SetBillingFacade(&mockBillingFacade{
			quoteFn: func(ctx context.Context, userID int64, ipCountry string, req billing_models.QuoteRequest) (billing_models.QuoteResponse, error) {
				assert.Equal(t, int64(42), userID)
				capturedCountries = append(capturedCountries, ipCountry)
				return billing_models.QuoteResponse{PlanCode: req.PlanCode, Currency: req.Currency, TaxCountryCode: ipCountry, GrossAmountMinor: 999}, nil
			},
		})

		router := setupBillingTestRouter(42, "", nil)

		// With CF-IPCountry: DE
		w1 := httptest.NewRecorder()
		req1 := httptest.NewRequest(http.MethodPost, "/billing/quote", bytes.NewBufferString(`{"plan_code":"plus_monthly","currency":"EUR"}`))
		req1.Header.Set("Content-Type", "application/json")
		req1.Header.Set("CF-IPCountry", "de")
		router.ServeHTTP(w1, req1)
		require.Equal(t, http.StatusOK, w1.Code)

		// Missing GeoIP header (must pass "", NOT default to "FR")
		w2 := httptest.NewRecorder()
		req2 := httptest.NewRequest(http.MethodPost, "/billing/quote", bytes.NewBufferString(`{"plan_code":"plus_monthly","currency":"EUR"}`))
		req2.Header.Set("Content-Type", "application/json")
		router.ServeHTTP(w2, req2)
		require.Equal(t, http.StatusOK, w2.Code)

		assert.Equal(t, []string{"DE", ""}, capturedCountries)
	})

	t.Run("POST /billing/checkout forwards Idempotency-Key header fallback and hashes IP/UA", func(t *testing.T) {
		var gotKey, gotCountry, gotIPHash, gotUAHash, gotEmail string
		SetBillingFacade(&mockBillingFacade{
			checkoutFn: func(ctx context.Context, userID int64, ipCountry, ipHash, uaHash, userEmail string, req billing_models.CreateCheckoutRequest) (billing_models.CreateCheckoutResponse, error) {
				gotKey = req.IdempotencyKey
				gotCountry = ipCountry
				gotIPHash = ipHash
				gotUAHash = uaHash
				gotEmail = userEmail
				return billing_models.CreateCheckoutResponse{CheckoutID: 555, Provider: billing_models.ProviderGoCardless, RedirectURL: "https://pay.numan.app/ok"}, nil
			},
		})

		meta := &compliance_models.ClientMeta{
			IP:            "203.0.113.10",
			SourcePort:    44321,
			UserAgentHash: strings.Repeat("b", 64),
		}
		router := setupBillingTestRouter(42, "alice@numan.app", meta)

		payload := `{
			"plan_code":"plus_monthly",
			"currency":"EUR",
			"success_url":"https://numan.app/billing/success",
			"cancel_url":"https://numan.app/billing/cancel",
			"consent":{
				"terms_version":"2026-01",
				"terms_accepted":true,
				"auto_renewal_accepted":true,
				"withdrawal_waiver_accepted":true,
				"waiver_text_hash":"` + strings.Repeat("a", 64) + `"
			}
		}`
		req := httptest.NewRequest(http.MethodPost, "/billing/checkout", bytes.NewBufferString(payload))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", "idem-header-0001")
		req.Header.Set("X-GeoIP-Country", "FR")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)

		require.Equal(t, http.StatusOK, w.Code)
		assert.Equal(t, "idem-header-0001", gotKey)
		assert.Equal(t, "FR", gotCountry)
		expectedIPSum := sha256.Sum256([]byte("203.0.113.10"))
		assert.Equal(t, hex.EncodeToString(expectedIPSum[:]), gotIPHash)
		assert.Equal(t, strings.Repeat("b", 64), gotUAHash)
		assert.Equal(t, "alice@numan.app", gotEmail)
	})

	t.Run("GET /billing/entitlement and /billing/subscription", func(t *testing.T) {
		SetBillingFacade(&mockBillingFacade{})
		router := setupBillingTestRouter(42, "", nil)

		wEnt := httptest.NewRecorder()
		router.ServeHTTP(wEnt, httptest.NewRequest(http.MethodGet, "/billing/entitlement", nil))
		require.Equal(t, http.StatusOK, wEnt.Code)
		var ent billing_models.EntitlementView
		require.NoError(t, json.Unmarshal(wEnt.Body.Bytes(), &ent))
		assert.Equal(t, int64(42), ent.UserID)
		assert.Equal(t, billing_models.TierPlus, ent.Tier)

		wSub := httptest.NewRecorder()
		router.ServeHTTP(wSub, httptest.NewRequest(http.MethodGet, "/billing/subscription", nil))
		require.Equal(t, http.StatusOK, wSub.Code)
		var sub billing_models.SubscriptionRecord
		require.NoError(t, json.Unmarshal(wSub.Body.Bytes(), &sub))
		assert.Equal(t, int64(77), sub.ID)
	})

	t.Run("POST /billing/subscription/cancel", func(t *testing.T) {
		SetBillingFacade(&mockBillingFacade{})
		router := setupBillingTestRouter(42, "alice@numan.app", nil)

		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/billing/subscription/cancel", bytes.NewBufferString(`{"subscription_id":77,"immediate":false,"reason":"too expensive"}`))
		req.Header.Set("Content-Type", "application/json")
		router.ServeHTTP(w, req)
		require.Equal(t, http.StatusOK, w.Code)

		var out billing_models.CancelSubscriptionResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		assert.Equal(t, int64(77), out.SubscriptionID)
		assert.True(t, out.CancelAtPeriodEnd)
	})

	t.Run("POST /billing/invoices/list accepts JSON body and empty body", func(t *testing.T) {
		SetBillingFacade(&mockBillingFacade{})
		router := setupBillingTestRouter(42, "", nil)

		w1 := httptest.NewRecorder()
		req1 := httptest.NewRequest(http.MethodPost, "/billing/invoices/list", bytes.NewBufferString(`{"limit":20,"offset":0}`))
		req1.Header.Set("Content-Type", "application/json")
		router.ServeHTTP(w1, req1)
		require.Equal(t, http.StatusOK, w1.Code)
		var invs []billing_models.InvoiceRecord
		require.NoError(t, json.Unmarshal(w1.Body.Bytes(), &invs))
		require.Len(t, invs, 1)
		assert.Equal(t, "FAC-2026-000001", invs[0].InvoiceNumber)

		w2 := httptest.NewRecorder()
		router.ServeHTTP(w2, httptest.NewRequest(http.MethodPost, "/billing/invoices/list", nil))
		require.Equal(t, http.StatusOK, w2.Code)
	})

	t.Run("POST /billing/invoices/download returns application/pdf with security and integrity headers", func(t *testing.T) {
		pdfContent := []byte("%PDF-1.4\n%invoice-bytes\n%%EOF\n")
		sum := sha256.Sum256(pdfContent)
		expectedSHA := hex.EncodeToString(sum[:])

		SetBillingFacade(&mockBillingFacade{
			downloadInvFn: func(ctx context.Context, userID int64, invoiceID int64) (billing_models.InvoiceRecord, []byte, error) {
				assert.Equal(t, int64(42), userID)
				assert.Equal(t, int64(501), invoiceID)
				return billing_models.InvoiceRecord{
					ID:            501,
					InvoiceNumber: "FAC-2026-000001",
					PDFSHA256:     expectedSHA,
				}, pdfContent, nil
			},
		})
		router := setupBillingTestRouter(42, "", nil)

		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/billing/invoices/download", bytes.NewBufferString(`{"invoice_id":501}`))
		req.Header.Set("Content-Type", "application/json")
		router.ServeHTTP(w, req)

		require.Equal(t, http.StatusOK, w.Code)
		assert.Equal(t, "application/pdf", w.Header().Get("Content-Type"))
		assert.Equal(t, `attachment; filename="FAC-2026-000001.pdf"`, w.Header().Get("Content-Disposition"))
		assert.Equal(t, "nosniff", w.Header().Get("X-Content-Type-Options"))
		assert.Equal(t, "private, no-store", w.Header().Get("Cache-Control"))
		assert.Equal(t, expectedSHA, w.Header().Get("X-Document-SHA256"))
		assert.Equal(t, pdfContent, w.Body.Bytes())
	})

	t.Run("Admin endpoints happy paths (OSS, e-reporting, refund, VAT rate upsert)", func(t *testing.T) {
		SetBillingFacade(&mockBillingFacade{})
		router := setupBillingTestRouter(1, "", nil)

		// OSS export
		w1 := httptest.NewRecorder()
		req1 := httptest.NewRequest(http.MethodPost, "/admin/billing/exports/oss", bytes.NewBufferString(`{"year":2026,"quarter":1,"format":"json"}`))
		req1.Header.Set("Content-Type", "application/json")
		router.ServeHTTP(w1, req1)
		require.Equal(t, http.StatusOK, w1.Code)

		// e-Reporting export
		w2 := httptest.NewRecorder()
		req2 := httptest.NewRequest(http.MethodPost, "/admin/billing/exports/ereporting", bytes.NewBufferString(`{"year":2026,"quarter":1,"format":"csv"}`))
		req2.Header.Set("Content-Type", "application/json")
		router.ServeHTTP(w2, req2)
		require.Equal(t, http.StatusOK, w2.Code)

		// Admin refund (with Idempotency-Key header fallback)
		w3 := httptest.NewRecorder()
		req3 := httptest.NewRequest(http.MethodPost, "/admin/billing/refund", bytes.NewBufferString(`{"payment_id":900,"amount_minor":500,"reason":"customer goodwill"}`))
		req3.Header.Set("Content-Type", "application/json")
		req3.Header.Set("Idempotency-Key", "refund-idem-1")
		router.ServeHTTP(w3, req3)
		require.Equal(t, http.StatusOK, w3.Code)

		// Admin VAT rate upsert
		w4 := httptest.NewRecorder()
		req4 := httptest.NewRequest(http.MethodPost, "/admin/billing/vat-rates/set", bytes.NewBufferString(`{"country_code":"FR","rate_bps":2000,"rate_type":"standard","effective_from_ms":1700000000000,"legislation_ref":"CGI art. 278"}`))
		req4.Header.Set("Content-Type", "application/json")
		router.ServeHTTP(w4, req4)
		require.Equal(t, http.StatusOK, w4.Code)
	})

	t.Run("Invalid JSON 400 and error propagation without internal leak", func(t *testing.T) {
		SetBillingFacade(&mockBillingFacade{
			entitlementFn: func(ctx context.Context, userID int64) (billing_models.EntitlementView, error) {
				return billing_models.EntitlementView{}, numan_error.New("pq: password authentication failed for user billing_secret")
			},
			subFn: func(ctx context.Context, userID int64) (billing_models.SubscriptionRecord, error) {
				return billing_models.SubscriptionRecord{}, numan_error.NewNotFound(numan_error.CodeBillingSubscriptionNotFound, "Subscription not found.", nil)
			},
		})
		router := setupBillingTestRouter(42, "", nil)

		// Invalid JSON -> 400
		wBadJSON := httptest.NewRecorder()
		reqBad := httptest.NewRequest(http.MethodPost, "/billing/quote", bytes.NewBufferString(`{bad json`))
		reqBad.Header.Set("Content-Type", "application/json")
		router.ServeHTTP(wBadJSON, reqBad)
		assert.Equal(t, http.StatusBadRequest, wBadJSON.Code)

		// Raw internal error -> 500 without leaking raw DB string
		w500 := httptest.NewRecorder()
		router.ServeHTTP(w500, httptest.NewRequest(http.MethodGet, "/billing/entitlement", nil))
		require.Equal(t, http.StatusInternalServerError, w500.Code)
		assert.NotContains(t, w500.Body.String(), "billing_secret")
		assert.NotContains(t, w500.Body.String(), "password authentication")

		// Typed AppError -> preserves 404 and exact business code
		w404 := httptest.NewRecorder()
		router.ServeHTTP(w404, httptest.NewRequest(http.MethodGet, "/billing/subscription", nil))
		require.Equal(t, http.StatusNotFound, w404.Code)
		assert.Contains(t, w404.Body.String(), numan_error.CodeBillingSubscriptionNotFound)
	})
}
