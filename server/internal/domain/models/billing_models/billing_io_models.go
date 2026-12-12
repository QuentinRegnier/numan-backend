package billing_models

import (
	"encoding/hex"
	"strings"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
)

// QuoteRequest previews exact integer Net/VAT/Gross pricing and country-proof eligibility prior to checkout.
type QuoteRequest struct {
	PlanCode              string `json:"plan_code"`
	Currency              string `json:"currency"`
	BankCountryCode       string `json:"bank_country_code,omitempty"`
	ThirdProofType        string `json:"third_proof_type,omitempty"`
	ThirdProofCountryCode string `json:"third_proof_country_code,omitempty"`
}

// Validate checks QuoteRequest fields.
func (q QuoteRequest) Validate() error {
	if strings.TrimSpace(q.PlanCode) == "" || len(q.PlanCode) > 64 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Plan code is required.", nil)
	}
	if !IsSupportedCurrency(q.Currency) {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Currency must be EUR, GBP, or CHF.", nil)
	}
	if q.BankCountryCode != "" && !IsValidISO2Country(strings.ToUpper(q.BankCountryCode)) {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "BankCountryCode must be ISO-3166-1 alpha-2.", nil)
	}
	if q.ThirdProofCountryCode != "" && !IsValidISO2Country(strings.ToUpper(q.ThirdProofCountryCode)) {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "ThirdProofCountryCode must be ISO-3166-1 alpha-2.", nil)
	}
	if q.ThirdProofCountryCode != "" && strings.TrimSpace(q.ThirdProofType) == "" {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "ThirdProofType is required when ThirdProofCountryCode is set.", nil)
	}
	return nil
}

// QuoteResponse displays transparent net, VAT, and gross pricing before checkout confirmation.
type QuoteResponse struct {
	PlanCode           string `json:"plan_code"`
	Tier               string `json:"tier"`
	Mode               string `json:"mode"`
	Currency           string `json:"currency"`
	NetAmountMinor     int64  `json:"net_amount_minor"`
	VATAmountMinor     int64  `json:"vat_amount_minor"`
	GrossAmountMinor   int64  `json:"gross_amount_minor"`
	VATRateBps         int64  `json:"vat_rate_bps"`
	FXRateMicros       int64  `json:"fx_rate_micros"`
	EURNetAmountMinor  int64  `json:"eur_net_amount_minor"`
	TaxCountryCode     string `json:"tax_country_code"`
	OSSApplied         bool   `json:"oss_applied"`
	FranchiseApplied   bool   `json:"franchise_applied"`
	LegalMention       string `json:"legal_mention"`
	DecisionPolicy     string `json:"decision_policy"`
	RequiresThirdProof bool   `json:"requires_third_proof"`
}

// ConsentInput captures mandatory EU/French consumer-law disclosures at checkout.
type ConsentInput struct {
	TermsVersion             string `json:"terms_version"`
	TermsAccepted            bool   `json:"terms_accepted"`
	AutoRenewalAccepted      bool   `json:"auto_renewal_accepted"`
	WithdrawalWaiverAccepted bool   `json:"withdrawal_waiver_accepted"`
	WaiverTextHash           string `json:"waiver_text_hash"`
}

// Validate enforces consumer-law consent requirements.
func (c ConsentInput) Validate(mode string) error {
	if strings.TrimSpace(c.TermsVersion) == "" || len(c.TermsVersion) > 64 {
		return numan_error.NewBadRequest(numan_error.CodeBillingConsentRequired, "Valid terms_version is required.", nil)
	}
	if !c.TermsAccepted {
		return numan_error.NewBadRequest(numan_error.CodeBillingConsentRequired, "Explicit acceptance of Terms & Conditions is required.", nil)
	}
	if mode == ModeRecurring && !c.AutoRenewalAccepted {
		return numan_error.NewBadRequest(numan_error.CodeBillingConsentRequired, "Explicit auto-renewal acceptance is required for recurring subscriptions.", nil)
	}
	if !c.WithdrawalWaiverAccepted {
		return numan_error.NewBadRequest(numan_error.CodeBillingConsentRequired, "Explicit digital-service withdrawal waiver acceptance is required.", nil)
	}
	waiverHash := strings.TrimSpace(c.WaiverTextHash)
	if len(waiverHash) != 64 {
		return numan_error.NewBadRequest(numan_error.CodeBillingConsentRequired, "SHA-256 waiver_text_hash (64 hex chars) is required.", nil)
	}
	if _, errHex := hex.DecodeString(waiverHash); errHex != nil {
		return numan_error.NewBadRequest(numan_error.CodeBillingConsentRequired, "SHA-256 waiver_text_hash must be valid hexadecimal.", errHex)
	}
	return nil
}

// CreateCheckoutRequest is the public authenticated checkout creation request (POST /billing/checkout).
type CreateCheckoutRequest struct {
	IdempotencyKey        string       `json:"idempotency_key"`
	PlanCode              string       `json:"plan_code"`
	Currency              string       `json:"currency"`
	SuccessURL            string       `json:"success_url"`
	CancelURL             string       `json:"cancel_url"`
	BankCountryCode       string       `json:"bank_country_code,omitempty"`
	ThirdProofType        string       `json:"third_proof_type,omitempty"`
	ThirdProofCountryCode string       `json:"third_proof_country_code,omitempty"`
	AutoRenew             *bool        `json:"auto_renew,omitempty"`
	Consent               ConsentInput `json:"consent"`
}

// Validate checks CreateCheckoutRequest fields (redirect allowlist is enforced in service against dynamic config).
func (r CreateCheckoutRequest) Validate() error {
	if strings.TrimSpace(r.IdempotencyKey) == "" || len(r.IdempotencyKey) > 128 {
		return numan_error.NewBadRequest(numan_error.CodeBillingMissingIdempotency, "Idempotency key is required.", nil)
	}
	q := QuoteRequest{
		PlanCode:              r.PlanCode,
		Currency:              r.Currency,
		BankCountryCode:       r.BankCountryCode,
		ThirdProofType:        r.ThirdProofType,
		ThirdProofCountryCode: r.ThirdProofCountryCode,
	}
	if err := q.Validate(); err != nil {
		return err
	}
	if !isWellFormedHTTPSURL(r.SuccessURL) || !isWellFormedHTTPSURL(r.CancelURL) {
		return numan_error.NewBadRequest(numan_error.CodeBillingInvalidRedirectURL, "Redirect URLs must be valid HTTPS URLs.", nil)
	}
	return nil
}

// CreateCheckoutResponse returns the checkout session redirect URL and itemized tax quote.
type CreateCheckoutResponse struct {
	CheckoutID  int64         `json:"checkout_id"`
	Provider    string        `json:"provider"`
	RedirectURL string        `json:"redirect_url"`
	ExpiresAtMs int64         `json:"expires_at_ms"`
	Quote       QuoteResponse `json:"quote"`
}

// CancelSubscriptionRequest cancels an active user subscription via its original provider (POST /billing/subscription/cancel).
type CancelSubscriptionRequest struct {
	SubscriptionID int64  `json:"subscription_id"`
	Immediate      bool   `json:"immediate"`
	Reason         string `json:"reason,omitempty"`
}

// Validate checks CancelSubscriptionRequest.
func (r CancelSubscriptionRequest) Validate() error {
	if r.SubscriptionID <= 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Valid subscription_id is required.", nil)
	}
	if len(r.Reason) > 255 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Reason exceeds maximum length.", nil)
	}
	return nil
}

// CancelSubscriptionResponse confirms subscription cancellation and retained access period.
type CancelSubscriptionResponse struct {
	SubscriptionID     int64  `json:"subscription_id"`
	Status             string `json:"status"`
	CancelAtPeriodEnd  bool   `json:"cancel_at_period_end"`
	CurrentPeriodEndMs int64  `json:"current_period_end_ms"`
	CancelledAtMs      int64  `json:"cancelled_at_ms"`
}

// ListInvoicesRequest paginates a user's invoices via POST JSON body (make-perfect-route §23 compliant).
type ListInvoicesRequest struct {
	Limit  int `json:"limit"`
	Offset int `json:"offset"`
}

// Validate checks ListInvoicesRequest.
func (r ListInvoicesRequest) Validate() error {
	if r.Limit < 0 || r.Limit > 100 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Limit must be between 0 and 100.", nil)
	}
	if r.Offset < 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Offset must be non-negative.", nil)
	}
	return nil
}

// DownloadInvoiceRequest requests an authenticated invoice PDF download (POST /billing/invoices/download).
type DownloadInvoiceRequest struct {
	InvoiceID int64 `json:"invoice_id"`
}

// Validate checks DownloadInvoiceRequest.
func (r DownloadInvoiceRequest) Validate() error {
	if r.InvoiceID <= 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Valid invoice_id is required.", nil)
	}
	return nil
}

// DownloadCreditNoteRequest requests an authenticated credit note PDF download (POST /billing/credit-notes/download).
type DownloadCreditNoteRequest struct {
	CreditNoteID int64 `json:"credit_note_id"`
}

// Validate checks DownloadCreditNoteRequest.
func (r DownloadCreditNoteRequest) Validate() error {
	if r.CreditNoteID <= 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Valid credit_note_id is required.", nil)
	}
	return nil
}

// ListPublicPricesRequest lists active customer-facing plans/prices for the paywall (POST /billing/prices/list).
type ListPublicPricesRequest struct {
	Currency string `json:"currency,omitempty"` // EUR | GBP | CHF (defaults to EUR)
}

// Validate checks ListPublicPricesRequest.
func (r ListPublicPricesRequest) Validate() error {
	if strings.TrimSpace(r.Currency) != "" && !IsSupportedCurrency(r.Currency) {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Currency must be EUR, GBP, or CHF.", nil)
	}
	return nil
}

// PublicPriceItem describes one selectable plan or pass returned to the client paywall.
type PublicPriceItem struct {
	PlanCode         string  `json:"plan_code"`
	PriceID          *string `json:"price_id,omitempty"`
	Tier             string  `json:"tier"`
	Mode             string  `json:"mode"` // "recurring" | "one_off"
	PeriodDays       int     `json:"period_days"`
	Currency         string  `json:"currency"`
	GrossAmountMinor int64   `json:"gross_amount_minor"`
	Description      string  `json:"description"`
	AutoRenewDefault bool    `json:"auto_renew_default"`
	AutoRenewToggle  bool    `json:"auto_renew_toggle_allowed"`
}

// ListPublicPricesResponse returns all customer-available pricing options and hot-swappable policy flags.
type ListPublicPricesResponse struct {
	Currency             string            `json:"currency"`
	AllowOneOffPasses    bool              `json:"allow_one_off_passes"`
	AllowAutoRenewToggle bool              `json:"allow_auto_renew_toggle"`
	Prices               []PublicPriceItem `json:"prices"`
}

// ListPaymentsRequest paginates a user's full payment history (POST /billing/payments/list).
type ListPaymentsRequest struct {
	Limit  int `json:"limit"`
	Offset int `json:"offset"`
}

// Validate checks ListPaymentsRequest.
func (r ListPaymentsRequest) Validate() error {
	if r.Limit < 0 || r.Limit > 100 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Limit must be between 0 and 100.", nil)
	}
	if r.Offset < 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Offset must be non-negative.", nil)
	}
	return nil
}

// PaymentCreditNoteSummary summarizes an immutable credit note attached to a payment row.
type PaymentCreditNoteSummary struct {
	CreditNoteID     int64  `json:"credit_note_id"`
	CreditNoteNumber string `json:"credit_note_number"`
	GrossAmountMinor int64  `json:"gross_amount_minor"`
	ArchiveStatus    string `json:"archive_status"`
	Downloadable     bool   `json:"downloadable"`
	IssuedAtMs       int64  `json:"issued_at_ms"`
}

// UserPaymentHistoryItem exposes a payment in settings together with direct invoice & credit-note download handles.
type UserPaymentHistoryItem struct {
	PaymentID            int64                      `json:"payment_id"`
	SubscriptionID       *int64                     `json:"subscription_id,omitempty"`
	Provider             string                     `json:"provider"`
	Status               string                     `json:"status"`
	Currency             string                     `json:"currency"`
	NetAmountMinor       int64                      `json:"net_amount_minor"`
	VATAmountMinor       int64                      `json:"vat_amount_minor"`
	GrossAmountMinor     int64                      `json:"gross_amount_minor"`
	VATRateBps           int64                      `json:"vat_rate_bps"`
	FailureReason        string                     `json:"failure_reason,omitempty"`
	SettledAtMs          int64                      `json:"settled_at_ms"`
	CreatedAtMs          int64                      `json:"created_at_ms"`
	InvoiceID            *int64                     `json:"invoice_id,omitempty"`
	InvoiceNumber        string                     `json:"invoice_number,omitempty"`
	InvoiceArchiveStatus string                     `json:"invoice_archive_status,omitempty"`
	InvoiceDownloadable  bool                       `json:"invoice_downloadable"`
	CreditNotes          []PaymentCreditNoteSummary `json:"credit_notes,omitempty"`
}

// ListPaymentsResponse wraps paginated user payment history with invoice/credit-note metadata.
type ListPaymentsResponse struct {
	Payments []UserPaymentHistoryItem `json:"payments"`
	Limit    int                      `json:"limit"`
	Offset   int                      `json:"offset"`
}

// AdminUpsertProductRequest creates or updates a generic commerce product in billing.products.
type AdminUpsertProductRequest struct {
	ID           string  `json:"id,omitempty"`
	SKU          string  `json:"sku"`
	Kind         string  `json:"kind"` // subscription | pass | digital_good | bundle
	Name         string  `json:"name"`
	Description  string  `json:"description,omitempty"`
	PlanCode     string  `json:"plan_code,omitempty"`
	PriceID      *string `json:"price_id,omitempty"`
	Active       *bool   `json:"active,omitempty"`
	MetadataJSON string  `json:"metadata_json,omitempty"`
}

// Validate checks AdminUpsertProductRequest.
func (r AdminUpsertProductRequest) Validate() error {
	sku := strings.TrimSpace(r.SKU)
	if sku == "" || len(sku) > 64 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "SKU is required (1..64 chars).", nil)
	}
	if !IsValidProductKind(r.Kind) {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Kind must be subscription, pass, digital_good, or bundle.", nil)
	}
	if strings.TrimSpace(r.Name) == "" || len(r.Name) > 160 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Product name is required (1..160 chars).", nil)
	}
	if len(r.Description) > 1000 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Description exceeds maximum length.", nil)
	}
	return nil
}

// ListProductsRequest filters products for public or admin listings.
type ListProductsRequest struct {
	Kind       string `json:"kind,omitempty"`
	ActiveOnly bool   `json:"active_only,omitempty"`
	Limit      int    `json:"limit,omitempty"`
	Offset     int    `json:"offset,omitempty"`
}

// Validate checks ListProductsRequest.
func (r ListProductsRequest) Validate() error {
	if strings.TrimSpace(r.Kind) != "" && !IsValidProductKind(r.Kind) {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Invalid product kind filter.", nil)
	}
	if r.Limit < 0 || r.Limit > 100 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Limit must be between 0 and 100.", nil)
	}
	if r.Offset < 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Offset must be non-negative.", nil)
	}
	return nil
}

// ListProductsResponse wraps a list of catalog products.
type ListProductsResponse struct {
	Products []ProductRecord `json:"products"`
	Limit    int             `json:"limit"`
	Offset   int             `json:"offset"`
}

// ListOrdersRequest paginates orders for a user or admin.
type ListOrdersRequest struct {
	Limit  int `json:"limit,omitempty"`
	Offset int `json:"offset,omitempty"`
}

// Validate checks ListOrdersRequest.
func (r ListOrdersRequest) Validate() error {
	if r.Limit < 0 || r.Limit > 100 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Limit must be between 0 and 100.", nil)
	}
	if r.Offset < 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Offset must be non-negative.", nil)
	}
	return nil
}

// ListOrdersResponse wraps paginated commerce orders with line items.
type ListOrdersResponse struct {
	Orders []OrderRecord `json:"orders"`
	Limit  int           `json:"limit"`
	Offset int           `json:"offset"`
}

// AdminExportRequest requests a quarterly OSS or French e-reporting export under adminGroup.
type AdminExportRequest struct {
	Year    int    `json:"year"`
	Quarter int    `json:"quarter"`          // 1..4
	Format  string `json:"format,omitempty"` // "json" | "csv"
}

// Validate checks AdminExportRequest.
func (r AdminExportRequest) Validate() error {
	if r.Year < 2020 || r.Year > 2100 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Year must be between 2020 and 2100.", nil)
	}
	if r.Quarter < 1 || r.Quarter > 4 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Quarter must be between 1 and 4.", nil)
	}
	f := strings.ToLower(strings.TrimSpace(r.Format))
	if f != "" && f != "json" && f != "csv" {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Format must be json or csv.", nil)
	}
	return nil
}

// CurrencyExportTotals aggregates exact integer minor-unit totals for a single ISO-4217 currency.
// Prevents mixing distinct currencies (EUR/GBP/CHF) into a single scalar total.
type CurrencyExportTotals struct {
	Currency         string `json:"currency"`
	NetAmountMinor   int64  `json:"net_amount_minor"`
	VATAmountMinor   int64  `json:"vat_amount_minor"`
	GrossAmountMinor int64  `json:"gross_amount_minor"`
	RowCount         int    `json:"row_count"`
}

// AdminExportResponse wraps accounting export rows and summary totals in integer minor units.
// TotalEURNetMinor, TotalVATMinor, and TotalGrossMinor are normalized to EUR minor units using
// each row's authoritative FXRateMicros; TotalsByCurrency preserves exact native-currency totals.
type AdminExportResponse struct {
	ExportType       string                          `json:"export_type"`
	Year             int                             `json:"year"`
	Quarter          int                             `json:"quarter"`
	GeneratedAtMs    int64                           `json:"generated_at_ms"`
	TotalEURNetMinor int64                           `json:"total_eur_net_minor"`
	TotalVATMinor    int64                           `json:"total_vat_minor"`
	TotalGrossMinor  int64                           `json:"total_gross_minor"`
	TotalsByCurrency map[string]CurrencyExportTotals `json:"totals_by_currency,omitempty"`
	RowCount         int                             `json:"row_count"`
	Rows             []AccountingExportRow           `json:"rows"`
	CSVPayload       string                          `json:"csv_payload,omitempty"`
}

// AdminRefundRequest initiates an administrative refund routed to the payment's original provider.
type AdminRefundRequest struct {
	IdempotencyKey string `json:"idempotency_key"`
	PaymentID      int64  `json:"payment_id"`
	AmountMinor    int64  `json:"amount_minor"` // 0 = full refund
	Reason         string `json:"reason"`
}

// Validate checks AdminRefundRequest.
func (r AdminRefundRequest) Validate() error {
	if strings.TrimSpace(r.IdempotencyKey) == "" || len(r.IdempotencyKey) > 128 {
		return numan_error.NewBadRequest(numan_error.CodeBillingMissingIdempotency, "Idempotency key is required.", nil)
	}
	if r.PaymentID <= 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Valid payment_id is required.", nil)
	}
	if r.AmountMinor < 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "AmountMinor cannot be negative.", nil)
	}
	if strings.TrimSpace(r.Reason) == "" || len(r.Reason) > 255 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Reason is required (1..255 chars).", nil)
	}
	return nil
}

// AdminUpsertVATRateRequest registers a versioned VAT rate with effective dates and legislation reference.
type AdminUpsertVATRateRequest struct {
	CountryCode     string `json:"country_code"`
	RateBps         int64  `json:"rate_bps"`
	RateType        string `json:"rate_type"`
	EffectiveFromMs int64  `json:"effective_from_ms"`
	EffectiveToMs   *int64 `json:"effective_to_ms,omitempty"`
	LegislationRef  string `json:"legislation_ref"`
}

// Validate checks AdminUpsertVATRateRequest.
func (r AdminUpsertVATRateRequest) Validate() error {
	if !IsValidISO2Country(strings.ToUpper(r.CountryCode)) {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "CountryCode must be ISO-3166-1 alpha-2.", nil)
	}
	if r.RateBps < 0 || r.RateBps > 5000 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "RateBps must be between 0 and 5000 (0%..50%).", nil)
	}
	if r.RateType != "standard" && r.RateType != "digital" && r.RateType != "franchise_zero" {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "RateType must be standard, digital, or franchise_zero.", nil)
	}
	if r.EffectiveFromMs <= 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "EffectiveFromMs must be positive.", nil)
	}
	if r.EffectiveToMs != nil && *r.EffectiveToMs <= r.EffectiveFromMs {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "EffectiveToMs must be after EffectiveFromMs.", nil)
	}
	if strings.TrimSpace(r.LegislationRef) == "" || len(r.LegislationRef) > 255 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "LegislationRef is required.", nil)
	}
	return nil
}
