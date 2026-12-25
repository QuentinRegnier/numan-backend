package billing_models

import (
	"net/url"
	"strings"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
)

// ContractVersionV1 is the canonical inter-service HTTP/JSON contract version between server/ and serverless/payment/.
const ContractVersionV1 = "v1"

// Supported canonical provider identifiers (zero PSP SDK coupling in server/).
const (
	ProviderMock       = "mock"
	ProviderGoCardless = "gocardless"
	ProviderMollie     = "mollie"
	ProviderNovalnet   = "novalnet"
)

// Supported purchase modes.
const (
	ModeRecurring = "recurring"
	ModeOneOff    = "one_off"
)

// Supported ISO-4217 currencies.
const (
	CurrencyEUR = "EUR"
	CurrencyGBP = "GBP"
	CurrencyCHF = "CHF"
)

// Canonical webhook event types forwarded from serverless/payment to server/.
const (
	EventMandateCreated         = "mandate.created"
	EventMandateActive          = "mandate.active"
	EventMandateCancelled       = "mandate.cancelled"
	EventMandateFailed          = "mandate.failed"
	EventMandateExpired         = "mandate.expired"
	EventPaymentPending         = "payment.pending"
	EventPaymentSettled         = "payment.settled"
	EventPaymentFailedRecover   = "payment.failed_recoverable"
	EventPaymentFailedPermanent = "payment.failed_permanent"
	EventPaymentRefunded        = "payment.refunded"
	EventPaymentChargeback      = "payment.chargeback"
)

// Resource types for status reconciliation queries.
const (
	ResourcePayment = "payment"
	ResourceMandate = "mandate"
	ResourceRefund  = "refund"
)

// Canonical bare resource statuses returned by StatusResult.CanonicalStatus.
const (
	StatusPaymentPending           = "pending_settlement"
	StatusPaymentSettled           = "settled"
	StatusPaymentFailedRecover     = "failed_recoverable"
	StatusPaymentFailedPermanent   = "failed_permanent"
	StatusPaymentPartiallyRefunded = "partially_refunded"
	StatusPaymentRefunded          = "refunded"
	StatusPaymentChargeback        = "chargeback"

	StatusMandatePending   = "pending"
	StatusMandateActive    = "active"
	StatusMandateCancelled = "cancelled"
	StatusMandateFailed    = "failed"
	StatusMandateExpired   = "expired"

	StatusRefundPending   = "pending"
	StatusRefundSucceeded = "succeeded"
	StatusRefundFailed    = "failed"
)

// IsSupportedProvider validates that a canonical provider slug is well-formed
// (lowercase alphanumeric with _ or -, 2..32 chars, starting with a letter).
// server/ deliberately avoids a hardcoded PSP brand allowlist so adding or
// swapping adapters in serverless/payment/ requires zero main-backend code changes.
func IsSupportedProvider(provider string) bool {
	p := strings.ToLower(strings.TrimSpace(provider))
	if len(p) < 2 || len(p) > 32 {
		return false
	}
	if p[0] < 'a' || p[0] > 'z' {
		return false
	}
	for i := 1; i < len(p); i++ {
		ch := p[i]
		if !((ch >= 'a' && ch <= 'z') || (ch >= '0' && ch <= '9') || ch == '_' || ch == '-') {
			return false
		}
	}
	return true
}

// IsSupportedCurrency checks whether a currency code is one of EUR, GBP, CHF.
func IsSupportedCurrency(currency string) bool {
	switch strings.ToUpper(strings.TrimSpace(currency)) {
	case CurrencyEUR, CurrencyGBP, CurrencyCHF:
		return true
	default:
		return false
	}
}

// IsSupportedEventType checks whether a canonical webhook event type is valid.
func IsSupportedEventType(eventType string) bool {
	switch strings.TrimSpace(eventType) {
	case EventMandateCreated, EventMandateActive, EventMandateCancelled,
		EventMandateFailed, EventMandateExpired,
		EventPaymentPending, EventPaymentSettled,
		EventPaymentFailedRecover, EventPaymentFailedPermanent,
		EventPaymentRefunded, EventPaymentChargeback:
		return true
	default:
		return false
	}
}

// IsValidISO2Country validates an uppercase 2-letter ISO-3166-1 alpha-2 country code.
func IsValidISO2Country(code string) bool {
	if len(code) != 2 {
		return false
	}
	return code[0] >= 'A' && code[0] <= 'Z' && code[1] >= 'A' && code[1] <= 'Z'
}

// CheckoutCommand is the canonical v1 command sent from server/ to serverless/payment/.
type CheckoutCommand struct {
	Version        string            `json:"version"`
	IdempotencyKey string            `json:"idempotency_key"`
	CheckoutID     int64             `json:"checkout_id"`
	UserID         int64             `json:"user_id"`
	Provider       string            `json:"provider,omitempty"`
	Mode           string            `json:"mode"`
	PlanCode       string            `json:"plan_code"`
	AmountMinor    int64             `json:"amount_minor"`
	Currency       string            `json:"currency"`
	CountryCode    string            `json:"country_code"`
	CustomerEmail  string            `json:"customer_email,omitempty"`
	Description    string            `json:"description"`
	SuccessURL     string            `json:"success_url"`
	CancelURL      string            `json:"cancel_url"`
	Metadata       map[string]string `json:"metadata,omitempty"`
}

// Validate enforces strict contract invariants on CheckoutCommand.
func (c CheckoutCommand) Validate() error {
	if c.Version != ContractVersionV1 {
		return numan_error.NewBadRequest(numan_error.CodeUnsupportedSchemaVersion, "Unsupported contract version.", nil)
	}
	if strings.TrimSpace(c.IdempotencyKey) == "" || len(c.IdempotencyKey) > 128 {
		return numan_error.NewBadRequest(numan_error.CodeBillingMissingIdempotency, "Idempotency key is required (1..128 chars).", nil)
	}
	if c.CheckoutID <= 0 || c.UserID <= 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Valid checkout_id and user_id are required.", nil)
	}
	if c.Provider != "" && !IsSupportedProvider(c.Provider) {
		return numan_error.NewBadRequest(numan_error.CodeBillingInvalidProvider, "Unsupported payment provider.", nil)
	}
	if c.Mode != ModeRecurring && c.Mode != ModeOneOff {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Mode must be recurring or one_off.", nil)
	}
	if strings.TrimSpace(c.PlanCode) == "" || len(c.PlanCode) > 64 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Valid plan_code is required.", nil)
	}
	if c.AmountMinor <= 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "AmountMinor must be strictly positive.", nil)
	}
	if !IsSupportedCurrency(c.Currency) {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Currency must be EUR, GBP, or CHF.", nil)
	}
	if !IsValidISO2Country(c.CountryCode) {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "CountryCode must be ISO-3166-1 alpha-2.", nil)
	}
	if strings.TrimSpace(c.Description) == "" || len(c.Description) > 255 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Description is required (1..255 chars).", nil)
	}
	if !isWellFormedHTTPSURL(c.SuccessURL) || !isWellFormedHTTPSURL(c.CancelURL) {
		return numan_error.NewBadRequest(numan_error.CodeBillingInvalidRedirectURL, "Success and cancel URLs must be valid HTTPS URLs.", nil)
	}
	return nil
}

// CheckoutSession is returned by serverless/payment/ after initializing a provider checkout session.
type CheckoutSession struct {
	Version           string `json:"version"`
	Provider          string `json:"provider"`
	ExternalSessionID string `json:"external_session_id"`
	ExternalRefID     string `json:"external_ref_id"`
	RedirectURL       string `json:"redirect_url"`
	MandateID         string `json:"mandate_id,omitempty"`
	CustomerRefID     string `json:"customer_ref_id,omitempty"`
	MandateRUM        string `json:"mandate_rum,omitempty"`
	Status            string `json:"status"`
	ExpiresAtMs       int64  `json:"expires_at_ms"`
}

// Validate enforces strict contract invariants on CheckoutSession.
func (s CheckoutSession) Validate() error {
	if s.Version != ContractVersionV1 {
		return numan_error.NewBadRequest(numan_error.CodeUnsupportedSchemaVersion, "Unsupported contract version.", nil)
	}
	if !IsSupportedProvider(s.Provider) {
		return numan_error.NewBadRequest(numan_error.CodeBillingInvalidProvider, "Unsupported payment provider.", nil)
	}
	if strings.TrimSpace(s.ExternalSessionID) == "" || strings.TrimSpace(s.ExternalRefID) == "" {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "External session and reference IDs are required.", nil)
	}
	if !isWellFormedHTTPSURL(s.RedirectURL) {
		return numan_error.NewBadRequest(numan_error.CodeBillingInvalidRedirectURL, "RedirectURL must be a valid HTTPS URL.", nil)
	}
	return nil
}

// CancelMandateCommand instructs serverless/payment/ to cancel a mandate on its original provider.
type CancelMandateCommand struct {
	Version            string `json:"version"`
	IdempotencyKey     string `json:"idempotency_key"`
	Provider           string `json:"provider"`
	ExternalMandateRef string `json:"external_mandate_ref"`
	Reason             string `json:"reason,omitempty"`
}

// Validate enforces strict contract invariants on CancelMandateCommand.
func (c CancelMandateCommand) Validate() error {
	if c.Version != ContractVersionV1 {
		return numan_error.NewBadRequest(numan_error.CodeUnsupportedSchemaVersion, "Unsupported contract version.", nil)
	}
	if strings.TrimSpace(c.IdempotencyKey) == "" || len(c.IdempotencyKey) > 128 {
		return numan_error.NewBadRequest(numan_error.CodeBillingMissingIdempotency, "Idempotency key is required.", nil)
	}
	if !IsSupportedProvider(c.Provider) {
		return numan_error.NewBadRequest(numan_error.CodeBillingInvalidProvider, "Unsupported payment provider.", nil)
	}
	if strings.TrimSpace(c.ExternalMandateRef) == "" || len(c.ExternalMandateRef) > 128 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "ExternalMandateRef is required.", nil)
	}
	return nil
}

// CancelMandateResult is returned by serverless/payment/ upon mandate cancellation.
type CancelMandateResult struct {
	Version            string `json:"version"`
	Provider           string `json:"provider"`
	ExternalMandateRef string `json:"external_mandate_ref"`
	Status             string `json:"status"`
	CancelledAtMs      int64  `json:"cancelled_at_ms"`
}

// RecurringChargeCommand instructs serverless/payment/ to debit an active mandate/token off-session.
type RecurringChargeCommand struct {
	Version             string            `json:"version"`
	IdempotencyKey      string            `json:"idempotency_key"`
	Provider            string            `json:"provider"`
	ExternalMandateRef  string            `json:"external_mandate_ref"`
	ExternalCustomerRef string            `json:"external_customer_ref,omitempty"`
	SubscriptionID      int64             `json:"subscription_id"`
	UserID              int64             `json:"user_id"`
	AmountMinor         int64             `json:"amount_minor"`
	Currency            string            `json:"currency"`
	Description         string            `json:"description"`
	Metadata            map[string]string `json:"metadata,omitempty"`
}

// Validate enforces strict contract invariants on RecurringChargeCommand.
func (c RecurringChargeCommand) Validate() error {
	if c.Version != ContractVersionV1 {
		return numan_error.NewBadRequest(numan_error.CodeUnsupportedSchemaVersion, "Unsupported contract version.", nil)
	}
	if strings.TrimSpace(c.IdempotencyKey) == "" || len(c.IdempotencyKey) > 128 {
		return numan_error.NewBadRequest(numan_error.CodeBillingMissingIdempotency, "Idempotency key is required.", nil)
	}
	if !IsSupportedProvider(c.Provider) {
		return numan_error.NewBadRequest(numan_error.CodeBillingInvalidProvider, "Unsupported payment provider.", nil)
	}
	if strings.TrimSpace(c.ExternalMandateRef) == "" || len(c.ExternalMandateRef) > 128 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "ExternalMandateRef is required.", nil)
	}
	if len(c.ExternalCustomerRef) > 128 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "ExternalCustomerRef exceeds maximum length.", nil)
	}
	if c.SubscriptionID <= 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Valid subscription_id is required.", nil)
	}
	if c.AmountMinor <= 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Charge amount must be strictly positive.", nil)
	}
	if !IsSupportedCurrency(c.Currency) {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Currency must be EUR, GBP, or CHF.", nil)
	}
	if strings.TrimSpace(c.Description) == "" || len(c.Description) > 255 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Description is required (1..255 chars).", nil)
	}
	return nil
}

// RecurringChargeResult is returned by serverless/payment/ after initiating a recurring mandate charge.
type RecurringChargeResult struct {
	Version            string `json:"version"`
	Provider           string `json:"provider"`
	ExternalPaymentRef string `json:"external_payment_ref"`
	Status             string `json:"status"`
	CreatedAtMs        int64  `json:"created_at_ms"`
}

// RefundCommand instructs serverless/payment/ to execute a refund on a payment's original provider.
type RefundCommand struct {
	Version            string `json:"version"`
	IdempotencyKey     string `json:"idempotency_key"`
	Provider           string `json:"provider"`
	ExternalPaymentRef string `json:"external_payment_ref"`
	AmountMinor        int64  `json:"amount_minor"`
	Currency           string `json:"currency"`
	Reason             string `json:"reason,omitempty"`
}

// Validate enforces strict contract invariants on RefundCommand.
func (c RefundCommand) Validate() error {
	if c.Version != ContractVersionV1 {
		return numan_error.NewBadRequest(numan_error.CodeUnsupportedSchemaVersion, "Unsupported contract version.", nil)
	}
	if strings.TrimSpace(c.IdempotencyKey) == "" || len(c.IdempotencyKey) > 128 {
		return numan_error.NewBadRequest(numan_error.CodeBillingMissingIdempotency, "Idempotency key is required.", nil)
	}
	if !IsSupportedProvider(c.Provider) {
		return numan_error.NewBadRequest(numan_error.CodeBillingInvalidProvider, "Unsupported payment provider.", nil)
	}
	if strings.TrimSpace(c.ExternalPaymentRef) == "" || len(c.ExternalPaymentRef) > 128 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "ExternalPaymentRef is required.", nil)
	}
	if c.AmountMinor <= 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Refund amount must be strictly positive.", nil)
	}
	if !IsSupportedCurrency(c.Currency) {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Currency must be EUR, GBP, or CHF.", nil)
	}
	return nil
}

// RefundResult is returned by serverless/payment/ after refund initiation.
type RefundResult struct {
	Version           string `json:"version"`
	Provider          string `json:"provider"`
	ExternalRefundRef string `json:"external_refund_ref"`
	Status            string `json:"status"`
	RefundedAtMs      int64  `json:"refunded_at_ms"`
}

// StatusQuery asks serverless/payment/ for the canonical status of a payment, mandate, or refund on a provider.
type StatusQuery struct {
	Version       string `json:"version"`
	Provider      string `json:"provider"`
	ResourceType  string `json:"resource_type"`
	ExternalRefID string `json:"external_ref_id"`
	ParentRefID   string `json:"parent_ref_id,omitempty"`
}

// Validate enforces strict contract invariants on StatusQuery.
func (q StatusQuery) Validate() error {
	if q.Version != ContractVersionV1 {
		return numan_error.NewBadRequest(numan_error.CodeUnsupportedSchemaVersion, "Unsupported contract version.", nil)
	}
	if !IsSupportedProvider(q.Provider) {
		return numan_error.NewBadRequest(numan_error.CodeBillingInvalidProvider, "Unsupported payment provider.", nil)
	}
	if q.ResourceType != ResourcePayment && q.ResourceType != ResourceMandate && q.ResourceType != ResourceRefund {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "ResourceType must be payment, mandate, or refund.", nil)
	}
	if strings.TrimSpace(q.ExternalRefID) == "" || len(q.ExternalRefID) > 128 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "ExternalRefID is required.", nil)
	}
	if len(q.ParentRefID) > 128 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "ParentRefID exceeds maximum length.", nil)
	}
	return nil
}

// StatusResult is returned by serverless/payment/ for active reconciliation status queries.
type StatusResult struct {
	Version         string `json:"version"`
	Provider        string `json:"provider"`
	ResourceType    string `json:"resource_type"`
	ExternalRefID   string `json:"external_ref_id"`
	CanonicalStatus string `json:"canonical_status"`
	AmountMinor     int64  `json:"amount_minor,omitempty"`
	Currency        string `json:"currency,omitempty"`
	MandateRUM      string `json:"mandate_rum,omitempty"`
	BankCountryCode string `json:"bank_country_code,omitempty"`
	IBANHash        string `json:"iban_hash,omitempty"`
	FailureReason   string `json:"failure_reason,omitempty"`
	UpdatedAtMs     int64  `json:"updated_at_ms"`
}

// CanonicalWebhookEvent is the ONLY webhook payload format forwarded from serverless/payment/ to server/.
// Raw PSP payloads are NEVER forwarded across the trust boundary.
type CanonicalWebhookEvent struct {
	Version           string `json:"version"`
	EventID           string `json:"event_id"`
	Provider          string `json:"provider"`
	ExternalRefID     string `json:"external_ref_id"`
	CheckoutRefID     string `json:"checkout_ref_id,omitempty"`
	MandateRefID      string `json:"mandate_ref_id,omitempty"`
	CustomerRefID     string `json:"customer_ref_id,omitempty"`
	ParentRefID       string `json:"parent_ref_id,omitempty"`
	ExternalRefundRef string `json:"external_refund_ref,omitempty"`
	EventType         string `json:"event_type"`
	AmountMinor       int64  `json:"amount_minor,omitempty"`
	Currency          string `json:"currency,omitempty"`
	BankCountryCode   string `json:"bank_country_code,omitempty"`
	IBANHash          string `json:"iban_hash,omitempty"`
	MandateRUM        string `json:"mandate_rum,omitempty"`
	FailureReason     string `json:"failure_reason,omitempty"`
	OccurredAtMs      int64  `json:"occurred_at_ms"`
}

// Validate enforces strict schema and anti-injection checks on CanonicalWebhookEvent.
func (e CanonicalWebhookEvent) Validate() error {
	if e.Version != ContractVersionV1 {
		return numan_error.NewBadRequest(numan_error.CodeUnsupportedSchemaVersion, "Unsupported webhook contract version.", nil)
	}
	if strings.TrimSpace(e.EventID) == "" || len(e.EventID) > 128 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "EventID is required (1..128 chars).", nil)
	}
	if !IsSupportedProvider(e.Provider) {
		return numan_error.NewBadRequest(numan_error.CodeBillingInvalidProvider, "Unsupported payment provider.", nil)
	}
	if strings.TrimSpace(e.ExternalRefID) == "" || len(e.ExternalRefID) > 128 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "ExternalRefID is required (1..128 chars).", nil)
	}
	if len(e.CheckoutRefID) > 128 || len(e.MandateRefID) > 128 || len(e.CustomerRefID) > 128 || len(e.ParentRefID) > 128 || len(e.ExternalRefundRef) > 128 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Correlation reference ID exceeds maximum length.", nil)
	}
	if !IsSupportedEventType(e.EventType) {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Unsupported canonical webhook event type.", nil)
	}
	if e.AmountMinor < 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "AmountMinor cannot be negative.", nil)
	}
	if e.Currency != "" && !IsSupportedCurrency(e.Currency) {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Unsupported currency.", nil)
	}
	if e.BankCountryCode != "" && !IsValidISO2Country(e.BankCountryCode) {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "BankCountryCode must be ISO-3166-1 alpha-2.", nil)
	}
	if e.IBANHash != "" && len(e.IBANHash) > 128 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "IBANHash exceeds maximum length.", nil)
	}
	if e.OccurredAtMs <= 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "OccurredAtMs must be positive Unix milliseconds.", nil)
	}
	return nil
}

// Canonical webhook ingestion acknowledgement statuses (parity with serverless/payment/internal/contract/v1.go).
const (
	AckStatusProcessed = "processed"
	AckStatusDuplicate = "duplicate"
	AckStatusIgnored   = "ignored"
)

// WebhookIngestAck is returned by server/ to serverless/payment/ ONLY after durable PostgreSQL ACID commit.
type WebhookIngestAck struct {
	Version   string `json:"version"`
	EventID   string `json:"event_id"`
	Provider  string `json:"provider"`
	Status    string `json:"status"` // "processed" | "duplicate" | "ignored"
	AppliedAt int64  `json:"applied_at_ms"`
}

// ProvidersHealthResponse is returned by serverless/payment/ GET /internal/payment/v1/providers/health.
type ProvidersHealthResponse struct {
	Version        string            `json:"version"`
	ActiveProvider string            `json:"active_provider"`
	Providers      map[string]string `json:"providers"`
}

func isWellFormedHTTPSURL(raw string) bool {
	trimmed := strings.TrimSpace(raw)
	if len(trimmed) < len("https://")+1 || len(trimmed) > 2048 {
		return false
	}
	if !strings.EqualFold(trimmed[:8], "https://") {
		return false
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return false
	}
	if u.Scheme != "https" || u.Host == "" || u.User != nil {
		return false
	}
	return true
}
