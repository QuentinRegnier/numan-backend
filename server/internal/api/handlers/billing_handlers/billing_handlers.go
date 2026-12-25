package billing_handlers

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/jsoncodec"
	json "github.com/goccy/go-json"
	"io"
	"net/http"
	"strings"
	"sync"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/billing_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/compliance_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/gin-gonic/gin"
)

// BillingFacade decouples thin HTTP handlers from the billing service implementation.
type BillingFacade interface {
	GetQuote(ctx context.Context, userID int64, ipCountry string, req billing_models.QuoteRequest) (billing_models.QuoteResponse, error)
	CreateCheckout(ctx context.Context, userID int64, ipCountry, ipHash, uaHash, userEmail string, req billing_models.CreateCheckoutRequest) (billing_models.CreateCheckoutResponse, error)
	GetEntitlement(ctx context.Context, userID int64) (billing_models.EntitlementView, error)
	GetSubscription(ctx context.Context, userID int64) (billing_models.SubscriptionRecord, error)
	CancelSubscription(ctx context.Context, userID int64, userEmail string, req billing_models.CancelSubscriptionRequest) (billing_models.CancelSubscriptionResponse, error)
	ListInvoices(ctx context.Context, userID int64, req billing_models.ListInvoicesRequest) ([]billing_models.InvoiceRecord, error)
	DownloadInvoicePDF(ctx context.Context, userID int64, invoiceID int64) (billing_models.InvoiceRecord, []byte, error)
	AdminExportOSS(ctx context.Context, req billing_models.AdminExportRequest) (billing_models.AdminExportResponse, error)
	AdminExportEReporting(ctx context.Context, req billing_models.AdminExportRequest) (billing_models.AdminExportResponse, error)
	AdminRefundPayment(ctx context.Context, authorizedByUserID int64, req billing_models.AdminRefundRequest) (billing_models.RefundResult, error)
	AdminUpsertVATRate(ctx context.Context, req billing_models.AdminUpsertVATRateRequest) (billing_models.VATRateRecord, error)
}

var (
	billingFacadeMu sync.RWMutex
	billingFacade   BillingFacade
)

// SetBillingFacade registers the active BillingFacade implementation used by billing HTTP handlers.
func SetBillingFacade(f BillingFacade) {
	billingFacadeMu.Lock()
	billingFacade = f
	billingFacadeMu.Unlock()
}

func getBillingFacade() (BillingFacade, error) {
	billingFacadeMu.RLock()
	f := billingFacade
	billingFacadeMu.RUnlock()
	if f == nil {
		return nil, numan_error.NewAppError(
			http.StatusServiceUnavailable,
			numan_error.CodeServiceUnavailable,
			"Billing service is not initialized.",
			nil,
		)
	}
	return f, nil
}

// extractIPCountry reads the normalized ISO-3166-1 alpha-2 country code from edge GeoIP headers.
// When CF-IPCountry is present (including "XX"/"T1" unknown/Tor markers), it is authoritative and
// MUST NOT fall through to a client-spoofable X-GeoIP-Country header.
func extractIPCountry(c *gin.Context) string {
	cfRaw := strings.ToUpper(strings.TrimSpace(c.GetHeader("CF-IPCountry")))
	if cfRaw != "" {
		if cfRaw == "XX" || cfRaw == "T1" {
			return ""
		}
		if billing_models.IsValidISO2Country(cfRaw) {
			return cfRaw
		}
		return ""
	}
	geoRaw := strings.ToUpper(strings.TrimSpace(c.GetHeader("X-GeoIP-Country")))
	if geoRaw == "" || geoRaw == "XX" || geoRaw == "T1" {
		return ""
	}
	if billing_models.IsValidISO2Country(geoRaw) {
		return geoRaw
	}
	return ""
}

// extractClientNetworkHashes computes the SHA-256 IP hash and reads the User-Agent hash from ClientMeta context.
func extractClientNetworkHashes(c *gin.Context) (ipHash string, uaHash string) {
	meta := compliance_models.ClientMetaFromContext(c.Request.Context())
	clientIP := meta.IP
	if clientIP == "" || clientIP == "0.0.0.0" {
		clientIP = compliance_models.NormalizeClientIP(c.ClientIP())
	}
	ipSum := sha256.Sum256([]byte(clientIP))
	var hexBuf [64]byte
	hex.Encode(hexBuf[:], ipSum[:])
	ipHash = string(hexBuf[:])

	uaHash = meta.UserAgentHash
	if uaHash == "" {
		uaHash = compliance_models.HashUserAgent(c.GetHeader("User-Agent"))
	}
	return ipHash, uaHash
}

// decodeJSONBody decodes a JSON request body directly via encoding/json without invoking
// Gin's reflection-based struct validator (all billing models enforce strict rules in Validate()).
func decodeJSONBody(c *gin.Context, dst any, allowEmpty bool) error {
	if c.Request == nil || c.Request.Body == nil {
		if allowEmpty {
			return nil
		}
		return io.EOF
	}
	err := json.NewDecoder(c.Request.Body).Decode(dst)
	if err != nil && allowEmpty && numan_error.Is(err, io.EOF) {
		return nil
	}
	return err
}

func extractUserEmailFromContext(c *gin.Context) string {
	if raw, exists := c.Get("userEmail"); exists {
		if email, ok := raw.(string); ok {
			return strings.TrimSpace(email)
		}
	}
	return ""
}

func isSafeFilenameByte(ch byte) bool {
	return (ch >= 'A' && ch <= 'Z') || (ch >= 'a' && ch <= 'z') || (ch >= '0' && ch <= '9') || ch == '-' || ch == '_'
}

func sanitizePDFFilename(invoiceNumber string) string {
	trimmed := strings.TrimSpace(invoiceNumber)
	if trimmed == "" {
		return "invoice"
	}
	allSafe := true
	for i := 0; i < len(trimmed); i++ {
		if !isSafeFilenameByte(trimmed[i]) {
			allSafe = false
			break
		}
	}
	if allSafe {
		return trimmed
	}
	var b strings.Builder
	b.Grow(len(trimmed))
	for i := 0; i < len(trimmed); i++ {
		ch := trimmed[i]
		if isSafeFilenameByte(ch) {
			b.WriteByte(ch)
		}
	}
	if b.Len() == 0 {
		return "invoice"
	}
	return b.String()
}

// QuoteHandler godoc
// @Summary      Compute an itemized VAT/FX billing quote
// @Description  Computes exact integer Net, VAT, and Gross pricing along with EU VAT country-proof eligibility before checkout initiation.
// @Tags         Billing
// @Accept       json
// @Produce      json
// @Param        Authorization   header string                      true  "Bearer <jwt>"
// @Param        X-Signature     header string                      true  "Request HMAC signature"
// @Param        X-Timestamp     header string                      true  "Request Unix timestamp"
// @Param        CF-IPCountry    header string                      false "Edge ISO-3166-1 alpha-2 IP country code"
// @Param        X-GeoIP-Country header string                      false "Fallback GeoIP ISO-3166-1 alpha-2 country code"
// @Param        input           body   billing_models.QuoteRequest true  "Quote parameters"
// @Success      200 {object} billing_models.QuoteResponse
// @Failure      400 {object} numan_error.PublicErrorResponse "Invalid Payload or Country Proof Required"
// @Failure      401 {object} numan_error.PublicErrorResponse "Unauthorized"
// @Failure      403 {object} numan_error.PublicErrorResponse "Unsupported Country"
// @Failure      503 {object} numan_error.PublicErrorResponse "Service Unavailable"
// @Router       /billing/quote [post]
func QuoteHandler(c *gin.Context) {
	callerID, err := pkg.GetUserIDFromContext(c)
	if err != nil {
		numan_error.RespondWithError(c, err)
		return
	}

	svc, err := getBillingFacade()
	if err != nil {
		numan_error.RespondWithError(c, err)
		return
	}

	var req billing_models.QuoteRequest
	if errBind := decodeJSONBody(c, &req, false); errBind != nil {
		numan_error.RespondWithError(c, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Invalid JSON payload for billing quote.", errBind))
		return
	}
	if errVal := req.Validate(); errVal != nil {
		numan_error.RespondWithError(c, errVal)
		return
	}

	resp, errSvc := svc.GetQuote(c.Request.Context(), callerID, extractIPCountry(c), req)
	if errSvc != nil {
		numan_error.RespondWithError(c, errSvc)
		return
	}

	jsoncodec.WriteJSON(c, http.StatusOK, resp)
}

// CreateCheckoutHandler godoc
// @Summary      Create an idempotent billing checkout session
// @Description  Validates consumer-law consent, redirect allowlist, and VAT country proof, records consent evidence hashes (IP/UA), and initiates a provider checkout session. Accepts Idempotency-Key header as fallback if body idempotency_key is omitted.
// @Tags         Billing
// @Accept       json
// @Produce      json
// @Param        Authorization   header string                               true  "Bearer <jwt>"
// @Param        X-Signature     header string                               true  "Request HMAC signature"
// @Param        X-Timestamp     header string                               true  "Request Unix timestamp"
// @Param        Idempotency-Key header string                               false "Fallback idempotency key when omitted from body"
// @Param        CF-IPCountry    header string                               false "Edge ISO-3166-1 alpha-2 IP country code"
// @Param        X-GeoIP-Country header string                               false "Fallback GeoIP ISO-3166-1 alpha-2 country code"
// @Param        input           body   billing_models.CreateCheckoutRequest true  "Checkout initiation payload"
// @Success      200 {object} billing_models.CreateCheckoutResponse
// @Failure      400 {object} numan_error.PublicErrorResponse "Invalid Payload, Missing Idempotency Key, or Consent Required"
// @Failure      401 {object} numan_error.PublicErrorResponse "Unauthorized"
// @Failure      403 {object} numan_error.PublicErrorResponse "IBAN Blacklisted or Country Not Supported"
// @Failure      502 {object} numan_error.PublicErrorResponse "Payment Gateway Error"
// @Failure      503 {object} numan_error.PublicErrorResponse "Service Unavailable"
// @Router       /billing/checkout [post]
func CreateCheckoutHandler(c *gin.Context) {
	callerID, err := pkg.GetUserIDFromContext(c)
	if err != nil {
		numan_error.RespondWithError(c, err)
		return
	}

	svc, err := getBillingFacade()
	if err != nil {
		numan_error.RespondWithError(c, err)
		return
	}

	var req billing_models.CreateCheckoutRequest
	if errBind := decodeJSONBody(c, &req, false); errBind != nil {
		numan_error.RespondWithError(c, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Invalid JSON payload for checkout creation.", errBind))
		return
	}
	if strings.TrimSpace(req.IdempotencyKey) == "" {
		req.IdempotencyKey = strings.TrimSpace(c.GetHeader("Idempotency-Key"))
	}
	if errVal := req.Validate(); errVal != nil {
		numan_error.RespondWithError(c, errVal)
		return
	}

	ipHash, uaHash := extractClientNetworkHashes(c)
	resp, errSvc := svc.CreateCheckout(
		c.Request.Context(),
		callerID,
		extractIPCountry(c),
		ipHash,
		uaHash,
		extractUserEmailFromContext(c),
		req,
	)
	if errSvc != nil {
		numan_error.RespondWithError(c, errSvc)
		return
	}

	jsoncodec.WriteJSON(c, http.StatusOK, resp)
}

// GetEntitlementHandler godoc
// @Summary      Get caller's active billing entitlement
// @Description  Returns the authenticated user's current entitlement projection (tier, status, valid_until_ms, cache_version) via L1/L2/L3 cascade. Parameterless GET for caller's own resource.
// @Tags         Billing
// @Produce      json
// @Param        Authorization header string true "Bearer <jwt>"
// @Param        X-Signature   header string true "Request HMAC signature"
// @Param        X-Timestamp   header string true "Request Unix timestamp"
// @Success      200 {object} billing_models.EntitlementView
// @Failure      401 {object} numan_error.PublicErrorResponse "Unauthorized"
// @Failure      503 {object} numan_error.PublicErrorResponse "Service Unavailable"
// @Router       /billing/entitlement [get]
func GetEntitlementHandler(c *gin.Context) {
	callerID, err := pkg.GetUserIDFromContext(c)
	if err != nil {
		numan_error.RespondWithError(c, err)
		return
	}

	svc, err := getBillingFacade()
	if err != nil {
		numan_error.RespondWithError(c, err)
		return
	}

	resp, errSvc := svc.GetEntitlement(c.Request.Context(), callerID)
	if errSvc != nil {
		numan_error.RespondWithError(c, errSvc)
		return
	}

	jsoncodec.WriteJSON(c, http.StatusOK, resp)
}

// GetSubscriptionHandler godoc
// @Summary      Get caller's active subscription details
// @Description  Returns the authenticated user's latest authoritative subscription record from PostgreSQL. Parameterless GET for caller's own resource.
// @Tags         Billing
// @Produce      json
// @Param        Authorization header string true "Bearer <jwt>"
// @Param        X-Signature   header string true "Request HMAC signature"
// @Param        X-Timestamp   header string true "Request Unix timestamp"
// @Success      200 {object} billing_models.SubscriptionRecord
// @Failure      401 {object} numan_error.PublicErrorResponse "Unauthorized"
// @Failure      403 {object} numan_error.PublicErrorResponse "Forbidden"
// @Failure      404 {object} numan_error.PublicErrorResponse "Subscription Not Found"
// @Failure      503 {object} numan_error.PublicErrorResponse "Service Unavailable"
// @Router       /billing/subscription [get]
func GetSubscriptionHandler(c *gin.Context) {
	callerID, err := pkg.GetUserIDFromContext(c)
	if err != nil {
		numan_error.RespondWithError(c, err)
		return
	}

	svc, err := getBillingFacade()
	if err != nil {
		numan_error.RespondWithError(c, err)
		return
	}

	resp, errSvc := svc.GetSubscription(c.Request.Context(), callerID)
	if errSvc != nil {
		numan_error.RespondWithError(c, errSvc)
		return
	}

	jsoncodec.WriteJSON(c, http.StatusOK, resp)
}

// CancelSubscriptionHandler godoc
// @Summary      Cancel caller's subscription
// @Description  Cancels an active subscription (at period end or immediately) through its original payment provider and dispatches durable-medium confirmation.
// @Tags         Billing
// @Accept       json
// @Produce      json
// @Param        Authorization header string                                   true "Bearer <jwt>"
// @Param        X-Signature   header string                                   true "Request HMAC signature"
// @Param        X-Timestamp   header string                                   true "Request Unix timestamp"
// @Param        input         body   billing_models.CancelSubscriptionRequest true "Subscription cancellation parameters"
// @Success      200 {object} billing_models.CancelSubscriptionResponse
// @Failure      400 {object} numan_error.PublicErrorResponse "Invalid Payload"
// @Failure      401 {object} numan_error.PublicErrorResponse "Unauthorized"
// @Failure      403 {object} numan_error.PublicErrorResponse "Forbidden"
// @Failure      404 {object} numan_error.PublicErrorResponse "Subscription Not Found"
// @Failure      409 {object} numan_error.PublicErrorResponse "Invalid State Transition"
// @Failure      503 {object} numan_error.PublicErrorResponse "Service Unavailable"
// @Router       /billing/subscription/cancel [post]
func CancelSubscriptionHandler(c *gin.Context) {
	callerID, err := pkg.GetUserIDFromContext(c)
	if err != nil {
		numan_error.RespondWithError(c, err)
		return
	}

	svc, err := getBillingFacade()
	if err != nil {
		numan_error.RespondWithError(c, err)
		return
	}

	var req billing_models.CancelSubscriptionRequest
	if errBind := decodeJSONBody(c, &req, false); errBind != nil {
		numan_error.RespondWithError(c, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Invalid JSON payload for subscription cancellation.", errBind))
		return
	}
	if errVal := req.Validate(); errVal != nil {
		numan_error.RespondWithError(c, errVal)
		return
	}

	resp, errSvc := svc.CancelSubscription(c.Request.Context(), callerID, extractUserEmailFromContext(c), req)
	if errSvc != nil {
		numan_error.RespondWithError(c, errSvc)
		return
	}

	jsoncodec.WriteJSON(c, http.StatusOK, resp)
}

// ListInvoicesHandler godoc
// @Summary      List caller's issued invoices
// @Description  Paginates the authenticated user's immutable accounting invoices via POST JSON body (zero query business parameters).
// @Tags         Billing
// @Accept       json
// @Produce      json
// @Param        Authorization header string                             true  "Bearer <jwt>"
// @Param        X-Signature   header string                             true  "Request HMAC signature"
// @Param        X-Timestamp   header string                             true  "Request Unix timestamp"
// @Param        input         body   billing_models.ListInvoicesRequest false "Pagination parameters (limit, offset)"
// @Success      200 {array}  billing_models.InvoiceRecord
// @Failure      400 {object} numan_error.PublicErrorResponse "Invalid Payload"
// @Failure      401 {object} numan_error.PublicErrorResponse "Unauthorized"
// @Failure      503 {object} numan_error.PublicErrorResponse "Service Unavailable"
// @Router       /billing/invoices/list [post]
func ListInvoicesHandler(c *gin.Context) {
	callerID, err := pkg.GetUserIDFromContext(c)
	if err != nil {
		numan_error.RespondWithError(c, err)
		return
	}

	svc, err := getBillingFacade()
	if err != nil {
		numan_error.RespondWithError(c, err)
		return
	}

	var req billing_models.ListInvoicesRequest
	if errBind := decodeJSONBody(c, &req, true); errBind != nil {
		numan_error.RespondWithError(c, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Invalid JSON payload for invoice listing.", errBind))
		return
	}
	if errVal := req.Validate(); errVal != nil {
		numan_error.RespondWithError(c, errVal)
		return
	}

	invoices, errSvc := svc.ListInvoices(c.Request.Context(), callerID, req)
	if errSvc != nil {
		numan_error.RespondWithError(c, errSvc)
		return
	}
	if invoices == nil {
		invoices = []billing_models.InvoiceRecord{}
	}

	jsoncodec.WriteJSON(c, http.StatusOK, invoices)
}

// DownloadInvoiceHandler godoc
// @Summary      Download an invoice PDF
// @Description  Retrieves the authenticated user's immutable invoice PDF from the dedicated billing vault (with SHA-256 integrity header and strict anti-sniffing/no-store headers).
// @Tags         Billing
// @Accept       json
// @Produce      application/pdf
// @Param        Authorization header string                                true "Bearer <jwt>"
// @Param        X-Signature   header string                                true "Request HMAC signature"
// @Param        X-Timestamp   header string                                true "Request Unix timestamp"
// @Param        input         body   billing_models.DownloadInvoiceRequest true "Invoice identifier"
// @Success      200 {file}   binary "Invoice PDF document"
// @Failure      400 {object} numan_error.PublicErrorResponse "Invalid Payload"
// @Failure      401 {object} numan_error.PublicErrorResponse "Unauthorized"
// @Failure      403 {object} numan_error.PublicErrorResponse "Forbidden"
// @Failure      404 {object} numan_error.PublicErrorResponse "Invoice Not Found"
// @Failure      503 {object} numan_error.PublicErrorResponse "Service Unavailable"
// @Router       /billing/invoices/download [post]
func DownloadInvoiceHandler(c *gin.Context) {
	callerID, err := pkg.GetUserIDFromContext(c)
	if err != nil {
		numan_error.RespondWithError(c, err)
		return
	}

	svc, err := getBillingFacade()
	if err != nil {
		numan_error.RespondWithError(c, err)
		return
	}

	var req billing_models.DownloadInvoiceRequest
	if errBind := decodeJSONBody(c, &req, false); errBind != nil {
		numan_error.RespondWithError(c, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Invalid JSON payload for invoice download.", errBind))
		return
	}
	if errVal := req.Validate(); errVal != nil {
		numan_error.RespondWithError(c, errVal)
		return
	}

	inv, pdfBytes, errSvc := svc.DownloadInvoicePDF(c.Request.Context(), callerID, req.InvoiceID)
	if errSvc != nil {
		numan_error.RespondWithError(c, errSvc)
		return
	}

	docSHA256 := strings.TrimSpace(inv.PDFSHA256)
	if docSHA256 == "" {
		sum := sha256.Sum256(pdfBytes)
		var hexBuf [64]byte
		hex.Encode(hexBuf[:], sum[:])
		docSHA256 = string(hexBuf[:])
	}

	filename := sanitizePDFFilename(inv.InvoiceNumber)
	c.Header("Content-Disposition", "attachment; filename=\""+filename+".pdf\"")
	c.Header("X-Content-Type-Options", "nosniff")
	c.Header("Cache-Control", "private, no-store")
	c.Header("X-Document-SHA256", docSHA256)
	c.Data(http.StatusOK, "application/pdf", pdfBytes)
}

// AdminOSSExportHandler godoc
// @Summary      Export quarterly EU OSS VAT accounting ledger (Admin)
// @Description  Generates an auditable quarterly EU OSS VAT declaration export in JSON or CSV using exact integer minor units.
// @Tags         Admin Billing
// @Accept       json
// @Produce      json
// @Param        Authorization header string                            true "Bearer <jwt>"
// @Param        X-Signature   header string                            true "Request HMAC signature"
// @Param        X-Timestamp   header string                            true "Request Unix timestamp"
// @Param        input         body   billing_models.AdminExportRequest true "Export period and format"
// @Success      200 {object} billing_models.AdminExportResponse
// @Failure      400 {object} numan_error.PublicErrorResponse "Invalid Payload"
// @Failure      401 {object} numan_error.PublicErrorResponse "Unauthorized"
// @Failure      403 {object} numan_error.PublicErrorResponse "Forbidden"
// @Failure      503 {object} numan_error.PublicErrorResponse "Service Unavailable"
// @Router       /admin/billing/exports/oss [post]
func AdminOSSExportHandler(c *gin.Context) {
	if _, err := pkg.GetUserIDFromContext(c); err != nil {
		numan_error.RespondWithError(c, err)
		return
	}

	svc, err := getBillingFacade()
	if err != nil {
		numan_error.RespondWithError(c, err)
		return
	}

	var req billing_models.AdminExportRequest
	if errBind := decodeJSONBody(c, &req, false); errBind != nil {
		numan_error.RespondWithError(c, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Invalid JSON payload for OSS export.", errBind))
		return
	}
	if errVal := req.Validate(); errVal != nil {
		numan_error.RespondWithError(c, errVal)
		return
	}

	resp, errSvc := svc.AdminExportOSS(c.Request.Context(), req)
	if errSvc != nil {
		numan_error.RespondWithError(c, errSvc)
		return
	}

	jsoncodec.WriteJSON(c, http.StatusOK, resp)
}

// AdminEReportingExportHandler godoc
// @Summary      Export quarterly French e-reporting B2C accounting ledger (Admin)
// @Description  Generates an auditable quarterly French B2C e-reporting export covering invoices and credit notes in exact integer minor units.
// @Tags         Admin Billing
// @Accept       json
// @Produce      json
// @Param        Authorization header string                            true "Bearer <jwt>"
// @Param        X-Signature   header string                            true "Request HMAC signature"
// @Param        X-Timestamp   header string                            true "Request Unix timestamp"
// @Param        input         body   billing_models.AdminExportRequest true "Export period and format"
// @Success      200 {object} billing_models.AdminExportResponse
// @Failure      400 {object} numan_error.PublicErrorResponse "Invalid Payload"
// @Failure      401 {object} numan_error.PublicErrorResponse "Unauthorized"
// @Failure      403 {object} numan_error.PublicErrorResponse "Forbidden"
// @Failure      503 {object} numan_error.PublicErrorResponse "Service Unavailable"
// @Router       /admin/billing/exports/ereporting [post]
func AdminEReportingExportHandler(c *gin.Context) {
	if _, err := pkg.GetUserIDFromContext(c); err != nil {
		numan_error.RespondWithError(c, err)
		return
	}

	svc, err := getBillingFacade()
	if err != nil {
		numan_error.RespondWithError(c, err)
		return
	}

	var req billing_models.AdminExportRequest
	if errBind := decodeJSONBody(c, &req, false); errBind != nil {
		numan_error.RespondWithError(c, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Invalid JSON payload for e-reporting export.", errBind))
		return
	}
	if errVal := req.Validate(); errVal != nil {
		numan_error.RespondWithError(c, errVal)
		return
	}

	resp, errSvc := svc.AdminExportEReporting(c.Request.Context(), req)
	if errSvc != nil {
		numan_error.RespondWithError(c, errSvc)
		return
	}

	jsoncodec.WriteJSON(c, http.StatusOK, resp)
}

// AdminRefundHandler godoc
// @Summary      Initiate an administrative payment refund (Admin)
// @Description  Routes an idempotent full or partial refund to the payment's original PSP via serverless/payment and triggers credit-note issuance.
// @Tags         Admin Billing
// @Accept       json
// @Produce      json
// @Param        Authorization   header string                            true  "Bearer <jwt>"
// @Param        X-Signature     header string                            true  "Request HMAC signature"
// @Param        X-Timestamp     header string                            true  "Request Unix timestamp"
// @Param        Idempotency-Key header string                            false "Fallback idempotency key when omitted from body"
// @Param        input           body   billing_models.AdminRefundRequest true  "Refund request parameters"
// @Success      200 {object} billing_models.RefundResult
// @Failure      400 {object} numan_error.PublicErrorResponse "Invalid Payload"
// @Failure      401 {object} numan_error.PublicErrorResponse "Unauthorized"
// @Failure      403 {object} numan_error.PublicErrorResponse "Forbidden"
// @Failure      404 {object} numan_error.PublicErrorResponse "Payment Not Found"
// @Failure      502 {object} numan_error.PublicErrorResponse "Payment Gateway Error"
// @Failure      503 {object} numan_error.PublicErrorResponse "Service Unavailable"
// @Router       /admin/billing/refund [post]
func AdminRefundHandler(c *gin.Context) {
	callerID, err := pkg.GetUserIDFromContext(c)
	if err != nil {
		numan_error.RespondWithError(c, err)
		return
	}

	svc, err := getBillingFacade()
	if err != nil {
		numan_error.RespondWithError(c, err)
		return
	}

	var req billing_models.AdminRefundRequest
	if errBind := decodeJSONBody(c, &req, false); errBind != nil {
		numan_error.RespondWithError(c, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Invalid JSON payload for admin refund.", errBind))
		return
	}
	if strings.TrimSpace(req.IdempotencyKey) == "" {
		req.IdempotencyKey = strings.TrimSpace(c.GetHeader("Idempotency-Key"))
	}
	if errVal := req.Validate(); errVal != nil {
		numan_error.RespondWithError(c, errVal)
		return
	}

	resp, errSvc := svc.AdminRefundPayment(c.Request.Context(), callerID, req)
	if errSvc != nil {
		numan_error.RespondWithError(c, errSvc)
		return
	}

	jsoncodec.WriteJSON(c, http.StatusOK, resp)
}

// AdminUpsertVATRateHandler godoc
// @Summary      Register or update a versioned VAT rate (Admin)
// @Description  Persists an effective-dated VAT rate (in integer basis points) with its legislation reference for reproducible tax calculations.
// @Tags         Admin Billing
// @Accept       json
// @Produce      json
// @Param        Authorization header string                                   true "Bearer <jwt>"
// @Param        X-Signature   header string                                   true "Request HMAC signature"
// @Param        X-Timestamp   header string                                   true "Request Unix timestamp"
// @Param        input         body   billing_models.AdminUpsertVATRateRequest true "Versioned VAT rate definition"
// @Success      200 {object} billing_models.VATRateRecord
// @Failure      400 {object} numan_error.PublicErrorResponse "Invalid Payload"
// @Failure      401 {object} numan_error.PublicErrorResponse "Unauthorized"
// @Failure      403 {object} numan_error.PublicErrorResponse "Forbidden"
// @Failure      503 {object} numan_error.PublicErrorResponse "Service Unavailable"
// @Router       /admin/billing/vat-rates/set [post]
func AdminUpsertVATRateHandler(c *gin.Context) {
	if _, err := pkg.GetUserIDFromContext(c); err != nil {
		numan_error.RespondWithError(c, err)
		return
	}

	svc, err := getBillingFacade()
	if err != nil {
		numan_error.RespondWithError(c, err)
		return
	}

	var req billing_models.AdminUpsertVATRateRequest
	if errBind := decodeJSONBody(c, &req, false); errBind != nil {
		numan_error.RespondWithError(c, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Invalid JSON payload for VAT rate update.", errBind))
		return
	}
	if errVal := req.Validate(); errVal != nil {
		numan_error.RespondWithError(c, errVal)
		return
	}

	resp, errSvc := svc.AdminUpsertVATRate(c.Request.Context(), req)
	if errSvc != nil {
		numan_error.RespondWithError(c, errSvc)
		return
	}

	jsoncodec.WriteJSON(c, http.StatusOK, resp)
}
