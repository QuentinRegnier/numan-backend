package billing_handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/billing_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg/logger"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBillingHandlers_StructuredLoggingZeroSecretLeaks(t *testing.T) {
	gin.SetMode(gin.TestMode)

	var logBuf bytes.Buffer
	origLog := logger.Log
	origLevel := zerolog.GlobalLevel()
	zerolog.SetGlobalLevel(zerolog.DebugLevel)
	logger.Log = zerolog.New(&logBuf)
	t.Cleanup(func() {
		logger.Log = origLog
		zerolog.SetGlobalLevel(origLevel)
		SetBillingFacade(nil)
		SetBillingCommerceFacade(nil)
		SetPriceCatalogFacade(nil)
	})

	const (
		sentinelJWT        = "eyJhbGciOiJIUzI1NiJ9.SENTINEL_JWT_SECRET_TOKEN.sig"
		sentinelHMAC       = "SENTINEL_HMAC_SIG_9988776655"
		sentinelXSecret    = "SENTINEL_RATCHET_SECRET_XYZ"
		sentinelPassword   = "SENTINEL_PASSWORD_HASH_BCRYPT"
		sentinelTOTP       = "SENTINEL_TOTP_BASE32_SECRET"
		sentinelDeviceID   = "SENTINEL_FIREBASE_DEVICE_ID_001"
		sentinelDBInternal = "pq: password=SENTINEL_DB_PASS host=10.0.0.99"
	)

	// Wire facades that simulate both nominal responses and internal error propagation
	bMock := &mockBillingFacade{
		entitlementFn: func(context.Context, int64) (billing_models.EntitlementView, error) {
			return billing_models.EntitlementView{}, numan_error.NewForbidden(numan_error.CodeForbidden, "Account blocked.", nil)
		},
		checkoutFn: func(context.Context, int64, string, string, string, string, billing_models.CreateCheckoutRequest) (billing_models.CreateCheckoutResponse, error) {
			return billing_models.CreateCheckoutResponse{}, numan_error.NewInternal(numan_error.New("upstream gateway timeout"))
		},
	}
	cMock := &mockCommerceFacade{
		listPaymentsFn: func(context.Context, int64, billing_models.ListPaymentsRequest) (billing_models.ListPaymentsResponse, error) {
			return billing_models.ListPaymentsResponse{}, numan_error.NewNotFound(numan_error.CodeNotFound, "No payment ledger.", nil)
		},
	}
	pMock := &mockPriceCatalogFacade{
		createFn: func(context.Context, int64, billing_models.AdminCreatePriceRequest) (billing_models.PriceRecord, error) {
			return billing_models.PriceRecord{}, numan_error.NewConflict(numan_error.CodeConflict, "Duplicate price.", nil)
		},
	}

	SetBillingFacade(bMock)
	SetBillingCommerceFacade(cMock)
	SetPriceCatalogFacade(pMock)

	r := gin.New()
	r.Use(func(c *gin.Context) {
		if c.GetHeader("X-Inject-Auth") != "none" {
			c.Set("userID", int64(4242))
		}
		traceID := "trace-billing-log-01"
		c.Set("trace_id", traceID)
		ctx := numan_log.WithTraceID(c.Request.Context(), traceID)
		if c.GetHeader("X-Inject-Auth") != "none" {
			ctx = numan_log.WithUserID(ctx, 4242)
		}
		c.Request = c.Request.WithContext(ctx)
		c.Next()
	})
	r.POST("/billing/quote", QuoteHandler)
	r.POST("/billing/checkout", CreateCheckoutHandler)
	r.GET("/billing/entitlement", GetEntitlementHandler)
	r.POST("/billing/payments/list", ListPaymentsHandler)
	r.POST("/billing/credit-notes/download", DownloadCreditNoteHandler)
	r.POST("/admin/billing/prices/create", AdminCreatePriceHandler)
	r.POST("/admin/billing/products/set", AdminUpsertProductHandler)

	attachSensitiveHeaders := func(req *http.Request) {
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+sentinelJWT)
		req.Header.Set("X-Signature", sentinelHMAC)
		req.Header.Set("X-Secret", sentinelXSecret)
		req.Header.Set("X-Device-ID", sentinelDeviceID)
		req.Header.Set("X-Password-Hash", sentinelPassword)
		req.Header.Set("X-TOTP-Secret", sentinelTOTP)
	}

	// 1. Nominal paths (must succeed cleanly without logging secrets)
	reqQuote := httptest.NewRequest(http.MethodPost, "/billing/quote", bytes.NewBufferString(`{"plan_code":"plus_monthly","currency":"EUR"}`))
	attachSensitiveHeaders(reqQuote)
	wQuote := httptest.NewRecorder()
	r.ServeHTTP(wQuote, reqQuote)
	require.Equal(t, http.StatusOK, wQuote.Code)

	reqProd := httptest.NewRequest(http.MethodPost, "/admin/billing/products/set", bytes.NewBufferString(`{"sku":"PASS_LOG_01","kind":"pass","name":"Pass"}`))
	attachSensitiveHeaders(reqProd)
	wProd := httptest.NewRecorder()
	r.ServeHTTP(wProd, reqProd)
	require.Equal(t, http.StatusOK, wProd.Code)

	// 2. Error paths across all 3 handler files (400, 401, 403, 404, 409, 500)
	// 400 validation error
	reqBad := httptest.NewRequest(http.MethodPost, "/billing/credit-notes/download", bytes.NewBufferString(`{"credit_note_id":-1}`))
	attachSensitiveHeaders(reqBad)
	wBad := httptest.NewRecorder()
	r.ServeHTTP(wBad, reqBad)
	require.Equal(t, http.StatusBadRequest, wBad.Code)

	// 401 unauthenticated error
	req401 := httptest.NewRequest(http.MethodPost, "/billing/payments/list", bytes.NewBufferString(`{}`))
	attachSensitiveHeaders(req401)
	req401.Header.Set("X-Inject-Auth", "none")
	w401 := httptest.NewRecorder()
	r.ServeHTTP(w401, req401)
	require.Equal(t, http.StatusUnauthorized, w401.Code)

	// 403 forbidden error
	req403 := httptest.NewRequest(http.MethodGet, "/billing/entitlement", nil)
	attachSensitiveHeaders(req403)
	w403 := httptest.NewRecorder()
	r.ServeHTTP(w403, req403)
	require.Equal(t, http.StatusForbidden, w403.Code)

	// 404 not found error
	req404 := httptest.NewRequest(http.MethodPost, "/billing/payments/list", bytes.NewBufferString(`{}`))
	attachSensitiveHeaders(req404)
	w404 := httptest.NewRecorder()
	r.ServeHTTP(w404, req404)
	require.Equal(t, http.StatusNotFound, w404.Code)

	// 409 conflict error
	req409 := httptest.NewRequest(http.MethodPost, "/admin/billing/prices/create", bytes.NewBufferString(`{"name":"Gold","price_type":"one_time","amount_eur_minor":500}`))
	attachSensitiveHeaders(req409)
	w409 := httptest.NewRecorder()
	r.ServeHTTP(w409, req409)
	require.Equal(t, http.StatusConflict, w409.Code)

	// 500 internal error
	checkoutBody := `{
		"idempotency_key":"idem-log-01",
		"plan_code":"plus_monthly",
		"currency":"EUR",
		"success_url":"https://numan.app/ok",
		"cancel_url":"https://numan.app/ko",
		"consent":{
			"terms_version":"2026-01",
			"terms_accepted":true,
			"auto_renewal_accepted":true,
			"withdrawal_waiver_accepted":true,
			"waiver_text_hash":"` + strings.Repeat("a", 64) + `"
		}
	}`
	req500 := httptest.NewRequest(http.MethodPost, "/billing/checkout", bytes.NewBufferString(checkoutBody))
	attachSensitiveHeaders(req500)
	w500 := httptest.NewRecorder()
	r.ServeHTTP(w500, req500)
	require.Equal(t, http.StatusInternalServerError, w500.Code)

	// 3. Assert zero secret leaks in captured structured logs
	logsRaw := logBuf.String()
	require.NotEmpty(t, logsRaw)
	for _, secret := range []string{
		sentinelJWT,
		sentinelHMAC,
		sentinelXSecret,
		sentinelPassword,
		sentinelTOTP,
		sentinelDeviceID,
		sentinelDBInternal,
	} {
		assert.NotContains(t, logsRaw, secret, "structured logs must never contain secret %q", secret)
	}

	// 4. Verify structured log lines preserve trace_id, user_id (on authenticated errors), error_code, and http_status
	lines := strings.Split(strings.TrimSpace(logsRaw), "\n")
	require.GreaterOrEqual(t, len(lines), 5)
	var saw500WithTraceAndUser bool
	for _, line := range lines {
		var entry map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &entry))
		assert.Equal(t, "trace-billing-log-01", entry[numan_log.LogKeyTraceID])
		assert.NotEmpty(t, entry[numan_log.LogKeyErrorCode])
		if status, ok := entry[numan_log.LogKeyHTTPStatus].(float64); ok && int(status) == http.StatusInternalServerError {
			assert.Equal(t, float64(4242), entry[numan_log.LogKeyUserID])
			saw500WithTraceAndUser = true
		}
	}
	assert.True(t, saw500WithTraceAndUser)

	// Keep unused import check clean if uuid isn't needed elsewhere
	_ = uuid.Nil
}
