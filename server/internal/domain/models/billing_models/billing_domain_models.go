package billing_models

import (
	"bytes"
	json "github.com/goccy/go-json"
	"strings"
)

// Subscription lifecycle states (canonical ACID state machine).
const (
	SubStatusPendingMandate       = "pending_mandate"
	SubStatusActive               = "active"
	SubStatusGracePeriod          = "grace_period"
	SubStatusCancelledAtPeriodEnd = "cancelled_at_period_end"
	SubStatusSuspended            = "suspended"
	SubStatusRevokedChargeback    = "revoked_chargeback"
	SubStatusExpired              = "expired"
)

// Payment lifecycle states (canonical ACID state machine).
const (
	PayStatusInitiated         = "initiated"
	PayStatusPendingSettlement = "pending_settlement"
	PayStatusSettled           = "settled"
	PayStatusPartiallyRefunded = "partially_refunded"
	PayStatusFailed            = "failed"
	PayStatusRefunded          = "refunded"
	PayStatusChargeback        = "chargeback"
)

// Mandate lifecycle states.
const (
	MandateStatusPending   = "pending"
	MandateStatusActive    = "active"
	MandateStatusCancelled = "cancelled"
	MandateStatusFailed    = "failed"
	MandateStatusExpired   = "expired"
)

// Entitlement tiers.
const (
	TierFree    = "free"
	TierPlus    = "plus"
	TierPremium = "premium"
)

// Archive statuses for invoice and credit note PDFs in the dedicated MinIO billing vault.
const (
	ArchiveStatusPending  = "pending"
	ArchiveStatusArchived = "archived"
	ArchiveStatusFailed   = "failed"
)

// EntitlementView is the L1 Redis / L2 Mongo / L3 Postgres entitlement projection.
// Redis & Mongo are strictly non-authoritative projections; PostgreSQL billing.subscriptions is authoritative.
type EntitlementView struct {
	UserID       int64  `json:"user_id" msgpack:"user_id" bson:"id"`
	Tier         string `json:"tier" msgpack:"tier" bson:"tier"`
	Status       string `json:"status" msgpack:"status" bson:"status"`
	ValidUntilMs int64  `json:"valid_until_ms" msgpack:"valid_until_ms" bson:"valid_until_ms"`
	CacheVersion int64  `json:"cache_version" msgpack:"cache_version" bson:"cache_version"`
	UpdatedAtMs  int64  `json:"updated_at_ms" msgpack:"updated_at_ms" bson:"updated_at_ms"`
}

// EntitlementEventPayload is broadcast over WebSocket (billing.entitlement_updated) after DB commit.
type EntitlementEventPayload struct {
	UserID       int64  `json:"user_id"`
	Tier         string `json:"tier"`
	Status       string `json:"status"`
	ValidUntilMs int64  `json:"valid_until_ms"`
	CacheVersion int64  `json:"cache_version"`
	Reason       string `json:"reason"`
	OccurredAtMs int64  `json:"occurred_at_ms"`
}

// PlanCatalogEntry represents an immutable pricing plan definition in integer minor units.
type PlanCatalogEntry struct {
	PlanCode      string `json:"plan_code"`
	Tier          string `json:"tier"`
	Mode          string `json:"mode"`
	PeriodDays    int    `json:"period_days"`
	GrossEURMinor int64  `json:"gross_eur_minor"`
	GrossGBPMinor int64  `json:"gross_gbp_minor"`
	GrossCHFMinor int64  `json:"gross_chf_minor"`
	Description   string `json:"description"`
}

// CheckoutRecord maps 1:1 to billing.checkouts.
type CheckoutRecord struct {
	ID                int64   `json:"id"`
	UserID            *int64  `json:"user_id,omitempty"`
	IdempotencyKey    string  `json:"idempotency_key"`
	Provider          string  `json:"provider"`
	Mode              string  `json:"mode"`
	PlanCode          string  `json:"plan_code"`
	PriceID           *string `json:"price_id,omitempty"`
	PriceSnapshotJSON string  `json:"price_snapshot_json,omitempty"`
	Status            string  `json:"status"`
	Currency          string  `json:"currency"`
	NetAmountMinor    int64   `json:"net_amount_minor"`
	VATAmountMinor    int64   `json:"vat_amount_minor"`
	GrossAmountMinor  int64   `json:"gross_amount_minor"`
	VATRateBps        int64   `json:"vat_rate_bps"`
	TaxCountryCode    string  `json:"tax_country_code"`
	OSSApplied        bool    `json:"oss_applied"`
	FXRateMicros      int64   `json:"fx_rate_micros"`
	ExternalSessionID string  `json:"external_session_id"`
	ExternalRefID     string  `json:"external_ref_id"`
	RedirectURL       string  `json:"redirect_url"`
	DisableAutoRenew  bool    `json:"disable_auto_renew"`
	ConsentID         *int64  `json:"consent_id,omitempty"`
	ExpiresAtMs       int64   `json:"expires_at_ms"`
	CreatedAtMs       int64   `json:"created_at_ms"`
	UpdatedAtMs       int64   `json:"updated_at_ms"`
}

// MandateRecord maps 1:1 to billing.mandates.
type MandateRecord struct {
	ID                  int64  `json:"id"`
	UserID              *int64 `json:"user_id,omitempty"`
	Provider            string `json:"provider"`
	ExternalMandateRef  string `json:"external_mandate_ref"`
	ExternalCustomerRef string `json:"external_customer_ref,omitempty"`
	MandateRUM          string `json:"mandate_rum"`
	Status              string `json:"status"`
	IBANHash            string `json:"iban_hash,omitempty"`
	BankCountryCode     string `json:"bank_country_code,omitempty"`
	SignedAtMs          int64  `json:"signed_at_ms"`
	CancelledAtMs       int64  `json:"cancelled_at_ms"`
	EvidenceJSON        string `json:"evidence_json,omitempty"`
	CreatedAtMs         int64  `json:"created_at_ms"`
	UpdatedAtMs         int64  `json:"updated_at_ms"`
}

// SubscriptionRecord maps 1:1 to billing.subscriptions.
type SubscriptionRecord struct {
	ID                      int64   `json:"id"`
	UserID                  *int64  `json:"user_id,omitempty"`
	Provider                string  `json:"provider"`
	PlanCode                string  `json:"plan_code"`
	PriceID                 *string `json:"price_id,omitempty"`
	PriceSnapshotJSON       string  `json:"price_snapshot_json,omitempty"`
	Tier                    string  `json:"tier"`
	Mode                    string  `json:"mode"`
	Status                  string  `json:"status"`
	MandateID               *int64  `json:"mandate_id,omitempty"`
	Currency                string  `json:"currency"`
	NetAmountMinor          int64   `json:"net_amount_minor"`
	VATAmountMinor          int64   `json:"vat_amount_minor"`
	GrossAmountMinor        int64   `json:"gross_amount_minor"`
	VATRateBps              int64   `json:"vat_rate_bps"`
	TaxCountryCode          string  `json:"tax_country_code"`
	OSSApplied              bool    `json:"oss_applied"`
	CurrentPeriodStartMs    int64   `json:"current_period_start_ms"`
	CurrentPeriodEndMs      int64   `json:"current_period_end_ms"`
	GraceUntilMs            int64   `json:"grace_until_ms"`
	CancelAtPeriodEnd       bool    `json:"cancel_at_period_end"`
	CancelledAtMs           int64   `json:"cancelled_at_ms"`
	NextRetryAtMs           int64   `json:"next_retry_at_ms"`
	RetryCount              int     `json:"retry_count"`
	AnnualRenewalNotifiedMs int64   `json:"annual_renewal_notified_at_ms"`
	SEPAPrenotifiedAtMs     int64   `json:"sepa_prenotified_at_ms"`
	ExpiryReminderSentAtMs  int64   `json:"expiry_reminder_sent_at_ms"`
	Version                 int64   `json:"version"`
	CreatedAtMs             int64   `json:"created_at_ms"`
	UpdatedAtMs             int64   `json:"updated_at_ms"`
}

// PaymentRecord maps 1:1 to billing.payments.
type PaymentRecord struct {
	ID                 int64  `json:"id"`
	UserID             *int64 `json:"user_id,omitempty"`
	SubscriptionID     *int64 `json:"subscription_id,omitempty"`
	CheckoutID         *int64 `json:"checkout_id,omitempty"`
	Provider           string `json:"provider"`
	ExternalPaymentRef string `json:"external_payment_ref"`
	IdempotencyKey     string `json:"idempotency_key,omitempty"`
	Status             string `json:"status"`
	Currency           string `json:"currency"`
	NetAmountMinor     int64  `json:"net_amount_minor"`
	VATAmountMinor     int64  `json:"vat_amount_minor"`
	GrossAmountMinor   int64  `json:"gross_amount_minor"`
	VATRateBps         int64  `json:"vat_rate_bps"`
	FXRateMicros       int64  `json:"fx_rate_micros"`
	EURNetAmountMinor  int64  `json:"eur_net_amount_minor"`
	TaxCountryCode     string `json:"tax_country_code"`
	BankCountryCode    string `json:"bank_country_code,omitempty"`
	IBANHash           string `json:"iban_hash,omitempty"`
	FailureReason      string `json:"failure_reason,omitempty"`
	FailureRecoverable bool   `json:"failure_recoverable"`
	SettledAtMs        int64  `json:"settled_at_ms"`
	CreatedAtMs        int64  `json:"created_at_ms"`
	UpdatedAtMs        int64  `json:"updated_at_ms"`
}

// Refund ledger statuses for durable cumulative partial/full refund accounting.
const (
	RefundStatusPending   = "pending"
	RefundStatusSucceeded = "succeeded"
	RefundStatusFailed    = "failed"
	RefundStatusAmbiguous = "ambiguous"
)

// RefundRecord maps 1:1 to billing.refunds (durable cumulative partial & full refund ledger).
type RefundRecord struct {
	ID                 int64  `json:"id"`
	PaymentID          int64  `json:"payment_id"`
	IdempotencyKey     string `json:"idempotency_key"`
	Provider           string `json:"provider"`
	ExternalRefundRef  string `json:"external_refund_ref"`
	AmountMinor        int64  `json:"amount_minor"`
	Currency           string `json:"currency"`
	Reason             string `json:"reason,omitempty"`
	Status             string `json:"status"`
	AuthorizedByUserID int64  `json:"authorized_by_user_id"`
	RequestedFull      bool   `json:"requested_full"`
	RequestHash        string `json:"request_hash,omitempty"`
	CreatedAtMs        int64  `json:"created_at_ms"`
	UpdatedAtMs        int64  `json:"updated_at_ms"`
}

// InvoiceRecord maps 1:1 to billing.invoices (immutable once issued).
type InvoiceRecord struct {
	ID                   int64  `json:"id"`
	InvoiceNumber        string `json:"invoice_number"`
	FiscalYear           int    `json:"fiscal_year"`
	UserID               *int64 `json:"user_id,omitempty"`
	CustomerRefHash      string `json:"customer_ref_hash"`
	CustomerSnapshotJSON string `json:"customer_snapshot_json"`
	PaymentID            int64  `json:"payment_id"`
	SubscriptionID       *int64 `json:"subscription_id,omitempty"`
	Provider             string `json:"provider"`
	ExternalRefID        string `json:"external_ref_id"`
	Currency             string `json:"currency"`
	NetAmountMinor       int64  `json:"net_amount_minor"`
	VATAmountMinor       int64  `json:"vat_amount_minor"`
	GrossAmountMinor     int64  `json:"gross_amount_minor"`
	VATRateBps           int64  `json:"vat_rate_bps"`
	FXRateMicros         int64  `json:"fx_rate_micros"`
	EURNetAmountMinor    int64  `json:"eur_net_amount_minor"`
	CustomerCountryCode  string `json:"customer_country_code"`
	OSSApplied           bool   `json:"oss_applied"`
	FranchiseApplied     bool   `json:"franchise_applied"`
	LegalMention         string `json:"legal_mention"`
	ServicePeriodStartMs int64  `json:"service_period_start_ms"`
	ServicePeriodEndMs   int64  `json:"service_period_end_ms"`
	IssuedAtMs           int64  `json:"issued_at_ms"`
	SettledAtMs          int64  `json:"settled_at_ms"`
	PDFStorageKey        string `json:"pdf_storage_key"`
	PDFSHA256            string `json:"pdf_sha256"`
	ArchiveStatus        string `json:"archive_status"`
	RetentionUntilMs     int64  `json:"retention_until_ms"`
	AnonymizedAtMs       int64  `json:"anonymized_at_ms"`
	CreatedAtMs          int64  `json:"created_at_ms"`
}

// CreditNoteRecord maps 1:1 to billing.credit_notes (immutable once issued).
type CreditNoteRecord struct {
	ID                  int64  `json:"id"`
	CreditNoteNumber    string `json:"credit_note_number"`
	FiscalYear          int    `json:"fiscal_year"`
	OriginalInvoiceID   int64  `json:"original_invoice_id"`
	UserID              *int64 `json:"user_id,omitempty"`
	PaymentID           *int64 `json:"payment_id,omitempty"`
	Reason              string `json:"reason"`
	Currency            string `json:"currency"`
	NetAmountMinor      int64  `json:"net_amount_minor"`
	VATAmountMinor      int64  `json:"vat_amount_minor"`
	GrossAmountMinor    int64  `json:"gross_amount_minor"`
	VATRateBps          int64  `json:"vat_rate_bps"`
	FXRateMicros        int64  `json:"fx_rate_micros"`
	EURNetAmountMinor   int64  `json:"eur_net_amount_minor"`
	CustomerCountryCode string `json:"customer_country_code"`
	IssuedAtMs          int64  `json:"issued_at_ms"`
	PDFStorageKey       string `json:"pdf_storage_key"`
	PDFSHA256           string `json:"pdf_sha256"`
	ArchiveStatus       string `json:"archive_status"`
	RetentionUntilMs    int64  `json:"retention_until_ms"`
	AnonymizedAtMs      int64  `json:"anonymized_at_ms"`
	CreatedAtMs         int64  `json:"created_at_ms"`
}

// VATCountryProofRecord maps 1:1 to billing.vat_country_proofs.
type VATCountryProofRecord struct {
	ID                    int64  `json:"id"`
	UserID                *int64 `json:"user_id,omitempty"`
	CheckoutID            *int64 `json:"checkout_id,omitempty"`
	PaymentID             *int64 `json:"payment_id,omitempty"`
	IPCountryCode         string `json:"ip_country_code"`
	BankCountryCode       string `json:"bank_country_code,omitempty"`
	ThirdProofType        string `json:"third_proof_type,omitempty"`
	ThirdProofCountryCode string `json:"third_proof_country_code,omitempty"`
	ResolvedCountryCode   string `json:"resolved_country_code"`
	DecisionPolicy        string `json:"decision_policy"`
	EvidenceHash          string `json:"evidence_hash"`
	RetentionUntilMs      int64  `json:"retention_until_ms"`
	CreatedAtMs           int64  `json:"created_at_ms"`
}

// ConsumerConsentRecord maps 1:1 to billing.consumer_consents.
type ConsumerConsentRecord struct {
	ID                       int64  `json:"id"`
	UserID                   *int64 `json:"user_id,omitempty"`
	CheckoutID               int64  `json:"checkout_id"`
	TermsVersion             string `json:"terms_version"`
	TermsAccepted            bool   `json:"terms_accepted"`
	AutoRenewalAccepted      bool   `json:"auto_renewal_accepted"`
	WithdrawalWaiverAccepted bool   `json:"withdrawal_waiver_accepted"`
	WaiverTextHash           string `json:"waiver_text_hash"`
	IPHash                   string `json:"ip_hash"`
	UAHash                   string `json:"ua_hash"`
	ConsentedAtMs            int64  `json:"consented_at_ms"`
	DurableMediumSentAtMs    int64  `json:"durable_medium_sent_at_ms"`
	RetentionUntilMs         int64  `json:"retention_until_ms"`
	CreatedAtMs              int64  `json:"created_at_ms"`
}

// VATRateRecord maps 1:1 to billing.vat_rates (versioned by effective timestamps).
type VATRateRecord struct {
	ID              int64  `json:"id"`
	CountryCode     string `json:"country_code"`
	RateBps         int64  `json:"rate_bps"`
	RateType        string `json:"rate_type"` // "standard" | "digital" | "franchise_zero"
	EffectiveFromMs int64  `json:"effective_from_ms"`
	EffectiveToMs   *int64 `json:"effective_to_ms,omitempty"`
	LegislationRef  string `json:"legislation_ref"`
	CreatedAtMs     int64  `json:"created_at_ms"`
}

// Canonical FX provider identifiers stored in billing.fx_rates.provider and Redis FX cache keys.
const (
	FXProviderFrankfurterBlended = "frankfurter_v2_blended"
	FXProviderFrankfurterECB     = "frankfurter_v2_ecb"
	FXProviderIdentity           = "identity"
)

// FXProviderAttribution captures complete provider-level provenance returned by
// Frankfurter v2 `?expand=providers`.
//   - Key: provider identifier (e.g. "ECB", "BOE", "SNB", "FRED").
//   - Date: provider-specific observation date (YYYY-MM-DD), which may differ from the aggregate rate date.
//   - Rate: exact decimal string as reported by the provider (NEVER float64).
//   - Excluded: optional boolean indicating whether Frankfurter excluded this provider from the blend (nil when omitted).
//   - Extra: preserves any additional/future optional provenance fields verbatim as raw JSON without silent data loss.
//
// Backward-compatible with legacy persisted rows containing only {"key":"...","rate":"..."}.
type FXProviderAttribution struct {
	Key      string                     `json:"key" msgpack:"key"`
	Date     string                     `json:"date,omitempty" msgpack:"date,omitempty"`
	Rate     string                     `json:"rate" msgpack:"rate"`
	Excluded *bool                      `json:"excluded,omitempty" msgpack:"excluded,omitempty"`
	Extra    map[string]json.RawMessage `json:"extra,omitempty" msgpack:"extra,omitempty"`
}

// UnmarshalJSON decodes a Frankfurter v2 provider attribution object without using float64
// and without silently discarding unknown optional provenance fields.
func (a *FXProviderAttribution) UnmarshalJSON(data []byte) error {
	var rawMap map[string]json.RawMessage
	if err := json.Unmarshal(data, &rawMap); err != nil {
		return err
	}
	*a = FXProviderAttribution{}
	for k, rawVal := range rawMap {
		trimmed := bytes.TrimSpace(rawVal)
		switch k {
		case "key":
			var s string
			if err := json.Unmarshal(trimmed, &s); err != nil {
				return err
			}
			a.Key = strings.TrimSpace(s)
		case "date":
			if bytes.Equal(trimmed, []byte("null")) {
				continue
			}
			var s string
			if err := json.Unmarshal(trimmed, &s); err != nil {
				return err
			}
			a.Date = strings.TrimSpace(s)
		case "rate":
			if bytes.Equal(trimmed, []byte("null")) {
				continue
			}
			if len(trimmed) >= 2 && trimmed[0] == '"' && trimmed[len(trimmed)-1] == '"' {
				var s string
				if err := json.Unmarshal(trimmed, &s); err != nil {
					return err
				}
				a.Rate = strings.TrimSpace(s)
			} else {
				var num json.Number
				dec := json.NewDecoder(bytes.NewReader(trimmed))
				dec.UseNumber()
				if err := dec.Decode(&num); err != nil {
					return err
				}
				a.Rate = strings.TrimSpace(num.String())
			}
		case "excluded":
			if bytes.Equal(trimmed, []byte("null")) {
				continue
			}
			var b bool
			if err := json.Unmarshal(trimmed, &b); err != nil {
				return err
			}
			a.Excluded = &b
		default:
			if a.Extra == nil {
				a.Extra = make(map[string]json.RawMessage)
			}
			cp := make(json.RawMessage, len(trimmed))
			copy(cp, trimmed)
			a.Extra[k] = cp
		}
	}
	return nil
}

// MarshalJSON encodes FXProviderAttribution as a flat JSON object preserving key, date, exact rate string,
// optional excluded flag, and any preserved Extra provenance fields at top level for lossless JSONB storage.
func (a FXProviderAttribution) MarshalJSON() ([]byte, error) {
	out := make(map[string]any, 4+len(a.Extra))
	for k, v := range a.Extra {
		if k == "key" || k == "date" || k == "rate" || k == "excluded" {
			continue
		}
		if len(bytes.TrimSpace(v)) > 0 {
			out[k] = v
		}
	}
	out["key"] = a.Key
	if strings.TrimSpace(a.Date) != "" {
		out["date"] = strings.TrimSpace(a.Date)
	}
	out["rate"] = a.Rate
	if a.Excluded != nil {
		out["excluded"] = *a.Excluded
	}
	return json.Marshal(out)
}

// FXFetchOptions configures provider selection and provenance retrieval for an upstream FX fetch.
type FXFetchOptions struct {
	// ProviderFilter selects a specific upstream official provider (e.g. "ecb" -> providers=ecb).
	// Empty string requests Frankfurter v2 default blended rates.
	ProviderFilter string
	// ExpandProviders requests provider-level attribution (`expand=providers`) for audit provenance.
	ExpandProviders bool
	// Historical requests the exact observation on or before asOf (`date=YYYY-MM-DD`).
	Historical bool
}

// FXRateRecord maps 1:1 to billing.fx_rates (reproducible integer micros: 1_000_000 = 1.000000).
type FXRateRecord struct {
	ID              int64  `json:"id" msgpack:"id"`
	BaseCurrency    string `json:"base_currency" msgpack:"base_currency"`
	QuoteCurrency   string `json:"quote_currency" msgpack:"quote_currency"`
	RateMicros      int64  `json:"rate_micros" msgpack:"rate_micros"`
	EffectiveDate   string `json:"effective_date" msgpack:"effective_date"` // YYYY-MM-DD
	Source          string `json:"source" msgpack:"source"`
	Provider        string `json:"provider" msgpack:"provider"`
	SeriesKey       string `json:"series_key,omitempty" msgpack:"series_key,omitempty"`
	IsBlended       bool   `json:"is_blended" msgpack:"is_blended"`
	AttributionJSON string `json:"attribution_json,omitempty" msgpack:"attribution_json,omitempty"`
	RetrievedAtMs   int64  `json:"retrieved_at_ms" msgpack:"retrieved_at_ms"`
	RoundingRule    string `json:"rounding_rule" msgpack:"rounding_rule"`
	CreatedAtMs     int64  `json:"created_at_ms" msgpack:"created_at_ms"`
}

// AccountingExportRow represents one auditable ledger row for OSS / French e-reporting exports.
type AccountingExportRow struct {
	DocumentType        string `json:"document_type"` // "invoice" | "credit_note"
	DocumentNumber      string `json:"document_number"`
	OriginalInvoiceRef  string `json:"original_invoice_ref,omitempty"`
	SettledAtMs         int64  `json:"settled_at_ms"`
	IssuedAtMs          int64  `json:"issued_at_ms"`
	Currency            string `json:"currency"`
	NetAmountMinor      int64  `json:"net_amount_minor"`
	VATAmountMinor      int64  `json:"vat_amount_minor"`
	VATRateBps          int64  `json:"vat_rate_bps"`
	GrossAmountMinor    int64  `json:"gross_amount_minor"`
	FXRateMicros        int64  `json:"fx_rate_micros"`
	EURNetAmountMinor   int64  `json:"eur_net_amount_minor"`
	CustomerCountryCode string `json:"customer_country_code"`
	OSSApplied          bool   `json:"oss_applied"`
	FranchiseApplied    bool   `json:"franchise_applied"`
	Provider            string `json:"provider"`
	ExternalRefID       string `json:"external_ref_id"`
}

// Generic Commerce catalog & order constants.
const (
	ProductKindSubscription = "subscription"
	ProductKindPass         = "pass"
	ProductKindDigitalGood  = "digital_good"
	ProductKindBundle       = "bundle"

	OrderStatusPending           = "pending"
	OrderStatusPaid              = "paid"
	OrderStatusFulfilled         = "fulfilled"
	OrderStatusCancelled         = "cancelled"
	OrderStatusRefunded          = "refunded"
	OrderStatusPartiallyRefunded = "partially_refunded"
)

// IsValidProductKind validates billing.products.kind values.
func IsValidProductKind(kind string) bool {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case ProductKindSubscription, ProductKindPass, ProductKindDigitalGood, ProductKindBundle:
		return true
	default:
		return false
	}
}

// ProductRecord maps 1:1 to billing.products (subscriptions, passes, digital goods, bundles).
type ProductRecord struct {
	ID           string  `json:"id"`
	SKU          string  `json:"sku"`
	Kind         string  `json:"kind"`
	Name         string  `json:"name"`
	Description  string  `json:"description,omitempty"`
	PlanCode     string  `json:"plan_code,omitempty"`
	PriceID      *string `json:"price_id,omitempty"`
	Active       bool    `json:"active"`
	MetadataJSON string  `json:"metadata_json,omitempty"`
	CreatedAtMs  int64   `json:"created_at_ms"`
	UpdatedAtMs  int64   `json:"updated_at_ms"`
}

// OrderRecord maps 1:1 to billing.orders (unified commerce order ledger).
type OrderRecord struct {
	ID               int64             `json:"id"`
	OrderNumber      string            `json:"order_number"`
	UserID           *int64            `json:"user_id,omitempty"`
	CheckoutID       *int64            `json:"checkout_id,omitempty"`
	PaymentID        *int64            `json:"payment_id,omitempty"`
	Status           string            `json:"status"`
	Currency         string            `json:"currency"`
	NetAmountMinor   int64             `json:"net_amount_minor"`
	VATAmountMinor   int64             `json:"vat_amount_minor"`
	GrossAmountMinor int64             `json:"gross_amount_minor"`
	TaxCountryCode   string            `json:"tax_country_code,omitempty"`
	MetadataJSON     string            `json:"metadata_json,omitempty"`
	FulfilledAtMs    int64             `json:"fulfilled_at_ms"`
	CreatedAtMs      int64             `json:"created_at_ms"`
	UpdatedAtMs      int64             `json:"updated_at_ms"`
	Items            []OrderItemRecord `json:"items,omitempty"`
}

// OrderItemRecord maps 1:1 to billing.order_items.
type OrderItemRecord struct {
	ID               int64   `json:"id"`
	OrderID          int64   `json:"order_id"`
	ProductID        *string `json:"product_id,omitempty"`
	PriceID          *string `json:"price_id,omitempty"`
	SKU              string  `json:"sku"`
	Title            string  `json:"title"`
	Quantity         int     `json:"quantity"`
	UnitGrossMinor   int64   `json:"unit_gross_minor"`
	NetAmountMinor   int64   `json:"net_amount_minor"`
	VATAmountMinor   int64   `json:"vat_amount_minor"`
	GrossAmountMinor int64   `json:"gross_amount_minor"`
	VATRateBps       int64   `json:"vat_rate_bps"`
	MetadataJSON     string  `json:"metadata_json,omitempty"`
	CreatedAtMs      int64   `json:"created_at_ms"`
}
