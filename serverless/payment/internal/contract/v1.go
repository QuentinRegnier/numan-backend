// Package contract defines the canonical v1 HTTP/JSON wire contracts exchanged
// between server/ and serverless/payment/.
//
// Zero compile-time coupling: these structs are intentionally mirrored by
// wire-compatible JSON schema rather than imported from server/.
package contract

import (
	"errors"
	"fmt"
	"net/url"
	"strings"
)

// ContractVersionV1 is the canonical inter-service HTTP/JSON contract version.
const ContractVersionV1 = "v1"

// Supported canonical provider identifiers.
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

// Ack statuses returned by server/ webhook ingest.
const (
	AckStatusProcessed = "processed"
	AckStatusDuplicate = "duplicate"
	AckStatusIgnored   = "ignored"
)

// ValidationError carries a machine-readable error code aligned with the wire contract.
type ValidationError struct {
	Code    string
	Message string
}

func (e *ValidationError) Error() string {
	return fmt.Sprintf("%s: %s", e.Code, e.Message)
}

func newValidationError(code, msg string) error {
	return &ValidationError{Code: code, Message: msg}
}

// IsSupportedProvider checks whether a canonical provider ID is recognized.
func IsSupportedProvider(provider string) bool {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case ProviderMock, ProviderGoCardless, ProviderMollie, ProviderNovalnet:
		return true
	default:
		return false
	}
}

// IsSupportedCurrency checks whether a currency code is EUR, GBP, or CHF.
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
		return newValidationError("UNSUPPORTED_SCHEMA_VERSION", "unsupported contract version")
	}
	if strings.TrimSpace(c.IdempotencyKey) == "" || len(c.IdempotencyKey) > 128 {
		return newValidationError("BILLING_MISSING_IDEMPOTENCY_KEY", "idempotency_key is required (1..128 chars)")
	}
	if c.CheckoutID <= 0 || c.UserID <= 0 {
		return newValidationError("INVALID_PAYLOAD", "valid checkout_id and user_id are required")
	}
	if c.Provider != "" && !IsSupportedProvider(c.Provider) {
		return newValidationError("BILLING_INVALID_PROVIDER", "unsupported payment provider")
	}
	if c.Mode != ModeRecurring && c.Mode != ModeOneOff {
		return newValidationError("INVALID_PAYLOAD", "mode must be recurring or one_off")
	}
	if strings.TrimSpace(c.PlanCode) == "" || len(c.PlanCode) > 64 {
		return newValidationError("INVALID_PAYLOAD", "valid plan_code is required")
	}
	if c.AmountMinor <= 0 {
		return newValidationError("INVALID_PAYLOAD", "amount_minor must be strictly positive")
	}
	if !IsSupportedCurrency(c.Currency) {
		return newValidationError("INVALID_PAYLOAD", "currency must be EUR, GBP, or CHF")
	}
	if !IsValidISO2Country(c.CountryCode) {
		return newValidationError("INVALID_PAYLOAD", "country_code must be ISO-3166-1 alpha-2")
	}
	if strings.TrimSpace(c.Description) == "" || len(c.Description) > 255 {
		return newValidationError("INVALID_PAYLOAD", "description is required (1..255 chars)")
	}
	if !isWellFormedHTTPSURL(c.SuccessURL) || !isWellFormedHTTPSURL(c.CancelURL) {
		return newValidationError("BILLING_INVALID_REDIRECT_URL", "success_url and cancel_url must be valid HTTPS URLs")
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
		return newValidationError("UNSUPPORTED_SCHEMA_VERSION", "unsupported contract version")
	}
	if !IsSupportedProvider(s.Provider) {
		return newValidationError("BILLING_INVALID_PROVIDER", "unsupported payment provider")
	}
	if strings.TrimSpace(s.ExternalSessionID) == "" || strings.TrimSpace(s.ExternalRefID) == "" {
		return newValidationError("INVALID_PAYLOAD", "external_session_id and external_ref_id are required")
	}
	if !isWellFormedHTTPSURL(s.RedirectURL) {
		return newValidationError("BILLING_INVALID_REDIRECT_URL", "redirect_url must be a valid HTTPS URL")
	}
	return nil
}

// MandateCommand requests standalone mandate creation on a payment gateway.
type MandateCommand struct {
	Version        string            `json:"version"`
	IdempotencyKey string            `json:"idempotency_key"`
	UserID         int64             `json:"user_id"`
	Provider       string            `json:"provider,omitempty"`
	CustomerRef    string            `json:"customer_ref,omitempty"`
	CustomerName   string            `json:"customer_name,omitempty"`
	CustomerEmail  string            `json:"customer_email,omitempty"`
	CountryCode    string            `json:"country_code"`
	Currency       string            `json:"currency"`
	Scheme         string            `json:"scheme,omitempty"`
	RawIBAN        string            `json:"raw_iban,omitempty"`
	Metadata       map[string]string `json:"metadata,omitempty"`
}

// Validate enforces strict contract invariants on MandateCommand.
func (c MandateCommand) Validate() error {
	if c.Version != ContractVersionV1 {
		return newValidationError("UNSUPPORTED_SCHEMA_VERSION", "unsupported contract version")
	}
	if strings.TrimSpace(c.IdempotencyKey) == "" || len(c.IdempotencyKey) > 128 {
		return newValidationError("BILLING_MISSING_IDEMPOTENCY_KEY", "idempotency_key is required")
	}
	if c.UserID <= 0 {
		return newValidationError("INVALID_PAYLOAD", "valid user_id is required")
	}
	if c.Provider != "" && !IsSupportedProvider(c.Provider) {
		return newValidationError("BILLING_INVALID_PROVIDER", "unsupported payment provider")
	}
	if !IsValidISO2Country(c.CountryCode) {
		return newValidationError("INVALID_PAYLOAD", "country_code must be ISO-3166-1 alpha-2")
	}
	if !IsSupportedCurrency(c.Currency) {
		return newValidationError("INVALID_PAYLOAD", "currency must be EUR, GBP, or CHF")
	}
	return nil
}

// MandateResult is returned after mandate creation (never contains raw IBAN).
type MandateResult struct {
	Version            string `json:"version"`
	Provider           string `json:"provider"`
	ExternalMandateRef string `json:"external_mandate_ref"`
	MandateRUM         string `json:"mandate_rum,omitempty"`
	Status             string `json:"status"`
	BankCountryCode    string `json:"bank_country_code,omitempty"`
	IBANHash           string `json:"iban_hash,omitempty"`
	CreatedAtMs        int64  `json:"created_at_ms"`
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
		return newValidationError("UNSUPPORTED_SCHEMA_VERSION", "unsupported contract version")
	}
	if strings.TrimSpace(c.IdempotencyKey) == "" || len(c.IdempotencyKey) > 128 {
		return newValidationError("BILLING_MISSING_IDEMPOTENCY_KEY", "idempotency_key is required")
	}
	if !IsSupportedProvider(c.Provider) {
		return newValidationError("BILLING_INVALID_PROVIDER", "unsupported payment provider")
	}
	if strings.TrimSpace(c.ExternalMandateRef) == "" || len(c.ExternalMandateRef) > 128 {
		return newValidationError("INVALID_PAYLOAD", "external_mandate_ref is required")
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

// RecurringChargeCommand instructs serverless/payment/ to initiate a recurring debit against an active mandate/token.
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
		return newValidationError("UNSUPPORTED_SCHEMA_VERSION", "unsupported contract version")
	}
	if strings.TrimSpace(c.IdempotencyKey) == "" || len(c.IdempotencyKey) > 128 {
		return newValidationError("BILLING_MISSING_IDEMPOTENCY_KEY", "idempotency_key is required")
	}
	if !IsSupportedProvider(c.Provider) {
		return newValidationError("BILLING_INVALID_PROVIDER", "unsupported payment provider")
	}
	if strings.TrimSpace(c.ExternalMandateRef) == "" || len(c.ExternalMandateRef) > 128 {
		return newValidationError("INVALID_PAYLOAD", "external_mandate_ref is required")
	}
	if len(c.ExternalCustomerRef) > 128 {
		return newValidationError("INVALID_PAYLOAD", "external_customer_ref exceeds maximum length")
	}
	if c.SubscriptionID <= 0 {
		return newValidationError("INVALID_PAYLOAD", "valid subscription_id is required")
	}
	if c.AmountMinor <= 0 {
		return newValidationError("INVALID_PAYLOAD", "charge amount must be strictly positive")
	}
	if !IsSupportedCurrency(c.Currency) {
		return newValidationError("INVALID_PAYLOAD", "currency must be EUR, GBP, or CHF")
	}
	if strings.TrimSpace(c.Description) == "" || len(c.Description) > 255 {
		return newValidationError("INVALID_PAYLOAD", "description is required (1..255 chars)")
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
		return newValidationError("UNSUPPORTED_SCHEMA_VERSION", "unsupported contract version")
	}
	if strings.TrimSpace(c.IdempotencyKey) == "" || len(c.IdempotencyKey) > 128 {
		return newValidationError("BILLING_MISSING_IDEMPOTENCY_KEY", "idempotency_key is required")
	}
	if !IsSupportedProvider(c.Provider) {
		return newValidationError("BILLING_INVALID_PROVIDER", "unsupported payment provider")
	}
	if strings.TrimSpace(c.ExternalPaymentRef) == "" || len(c.ExternalPaymentRef) > 128 {
		return newValidationError("INVALID_PAYLOAD", "external_payment_ref is required")
	}
	if c.AmountMinor <= 0 {
		return newValidationError("INVALID_PAYLOAD", "amount_minor must be strictly positive")
	}
	if !IsSupportedCurrency(c.Currency) {
		return newValidationError("INVALID_PAYLOAD", "currency must be EUR, GBP, or CHF")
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
		return newValidationError("UNSUPPORTED_SCHEMA_VERSION", "unsupported contract version")
	}
	if !IsSupportedProvider(q.Provider) {
		return newValidationError("BILLING_INVALID_PROVIDER", "unsupported payment provider")
	}
	if q.ResourceType != ResourcePayment && q.ResourceType != ResourceMandate && q.ResourceType != ResourceRefund {
		return newValidationError("INVALID_PAYLOAD", "resource_type must be payment, mandate, or refund")
	}
	if strings.TrimSpace(q.ExternalRefID) == "" || len(q.ExternalRefID) > 128 {
		return newValidationError("INVALID_PAYLOAD", "external_ref_id is required")
	}
	if len(q.ParentRefID) > 128 {
		return newValidationError("INVALID_PAYLOAD", "parent_ref_id exceeds maximum length")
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
// Raw PSP payloads and raw IBANs are NEVER forwarded across the trust boundary.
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
		return newValidationError("UNSUPPORTED_SCHEMA_VERSION", "unsupported webhook contract version")
	}
	if strings.TrimSpace(e.EventID) == "" || len(e.EventID) > 128 {
		return newValidationError("INVALID_PAYLOAD", "event_id is required (1..128 chars)")
	}
	if !IsSupportedProvider(e.Provider) {
		return newValidationError("BILLING_INVALID_PROVIDER", "unsupported payment provider")
	}
	if strings.TrimSpace(e.ExternalRefID) == "" || len(e.ExternalRefID) > 128 {
		return newValidationError("INVALID_PAYLOAD", "external_ref_id is required (1..128 chars)")
	}
	if len(e.CheckoutRefID) > 128 || len(e.MandateRefID) > 128 || len(e.CustomerRefID) > 128 || len(e.ParentRefID) > 128 || len(e.ExternalRefundRef) > 128 {
		return newValidationError("INVALID_PAYLOAD", "correlation reference id exceeds maximum length")
	}
	if !IsSupportedEventType(e.EventType) {
		return newValidationError("INVALID_PAYLOAD", "unsupported canonical webhook event type")
	}
	if e.AmountMinor < 0 {
		return newValidationError("INVALID_PAYLOAD", "amount_minor cannot be negative")
	}
	if e.Currency != "" && !IsSupportedCurrency(e.Currency) {
		return newValidationError("INVALID_PAYLOAD", "unsupported currency")
	}
	if e.BankCountryCode != "" && !IsValidISO2Country(e.BankCountryCode) {
		return newValidationError("INVALID_PAYLOAD", "bank_country_code must be ISO-3166-1 alpha-2")
	}
	if e.IBANHash != "" && len(e.IBANHash) > 128 {
		return newValidationError("INVALID_PAYLOAD", "iban_hash exceeds maximum length")
	}
	if e.OccurredAtMs <= 0 {
		return newValidationError("INVALID_PAYLOAD", "occurred_at_ms must be positive Unix milliseconds")
	}
	return nil
}

// WebhookIngestAck is returned by server/ to serverless/payment/ ONLY after durable PostgreSQL ACID commit.
type WebhookIngestAck struct {
	Version   string `json:"version"`
	EventID   string `json:"event_id"`
	Provider  string `json:"provider"`
	Status    string `json:"status"` // "processed" | "duplicate" | "ignored"
	AppliedAt int64  `json:"applied_at_ms"`
}

// Validate verifies that server/'s ingest ack confirms durable commit.
func (a WebhookIngestAck) Validate() error {
	if a.Version != ContractVersionV1 {
		return errors.New("invalid ingest ack version")
	}
	if strings.TrimSpace(a.EventID) == "" {
		return errors.New("missing event_id in ingest ack")
	}
	if !IsSupportedProvider(a.Provider) {
		return errors.New("invalid provider in ingest ack")
	}
	switch a.Status {
	case AckStatusProcessed, AckStatusDuplicate, AckStatusIgnored:
		return nil
	default:
		return fmt.Errorf("unexpected ingest ack status %q", a.Status)
	}
}

// ProvidersHealthResponse is returned by GET /internal/payment/v1/providers/health.
type ProvidersHealthResponse struct {
	Version        string            `json:"version"`
	ActiveProvider string            `json:"active_provider"`
	Providers      map[string]string `json:"providers"`
}

// IsValidHTTPSURL reports whether raw is a well-formed HTTPS URL without embedded credentials.
func IsValidHTTPSURL(raw string) bool {
	return isWellFormedHTTPSURL(raw)
}

func isWellFormedHTTPSURL(raw string) bool {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || len(trimmed) > 2048 {
		return false
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return false
	}
	if u.Scheme != "https" || u.Host == "" || u.Hostname() == "" || u.User != nil {
		return false
	}
	return true
}
