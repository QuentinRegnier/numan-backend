package billing_models

import (
	"net/http"
	"strings"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/google/uuid"
)

// Canonical price catalog types (extensible without introducing product/article coupling).
const (
	PriceTypeOneTime      = "one_time"
	PriceTypeSubscription = "subscription"
)

// Canonical subscription billing intervals (extensible to week/day later without breaking existing records).
const (
	BillingIntervalMonth = "month"
	BillingIntervalYear  = "year"
)

// Canonical pricing modes for commercial catalog entries.
const (
	PricingModeManual      = "manual"
	PricingModeAutoConvert = "auto_convert"
)

// Explicit deterministic commercial rounding policies applied ONLY to auto-converted commercial prices.
const (
	RoundingPolicyHalfUp = "half_up"
	RoundingPolicyCeil99 = "ceil_99"
	RoundingPolicyCeil95 = "ceil_95"
	RoundingPolicyCeil00 = "ceil_00"
)

// PriceAuditAction enumerates administrative mutations recorded in billing.price_audit_events.
const (
	PriceAuditActionCreate     = "create"
	PriceAuditActionUpdate     = "update"
	PriceAuditActionDeactivate = "deactivate"
)

// MaxPriceAmountMinor bounds individual commercial catalog prices to avoid int64 overflow in FX/margin/VAT math
// (100,000,000.00 major units = 10_000_000_000 minor units).
const MaxPriceAmountMinor int64 = 10_000_000_000

// MaxBillingIntervalCount bounds billing_interval_count (up to 120 months / 10 years).
const MaxBillingIntervalCount = 120

// IsValidPriceType returns true for supported catalog price types.
func IsValidPriceType(t string) bool {
	switch strings.ToLower(strings.TrimSpace(t)) {
	case PriceTypeOneTime, PriceTypeSubscription:
		return true
	default:
		return false
	}
}

// IsValidBillingInterval returns true for supported subscription intervals.
func IsValidBillingInterval(interval string) bool {
	switch strings.ToLower(strings.TrimSpace(interval)) {
	case BillingIntervalMonth, BillingIntervalYear:
		return true
	default:
		return false
	}
}

// IsValidRoundingPolicy returns true for supported deterministic commercial rounding rules.
func IsValidRoundingPolicy(policy string) bool {
	switch strings.ToLower(strings.TrimSpace(policy)) {
	case RoundingPolicyHalfUp, RoundingPolicyCeil99, RoundingPolicyCeil95, RoundingPolicyCeil00:
		return true
	default:
		return false
	}
}

// IsValidPriceUUID validates that id is a canonical non-nil RFC 4122 UUID string.
func IsValidPriceUUID(id string) bool {
	parsed, err := uuid.Parse(strings.TrimSpace(id))
	return err == nil && parsed != uuid.Nil
}

// PriceRecord maps 1:1 to PostgreSQL billing.prices.
// A PriceRecord is a mutable commercial catalog definition identified by a stable UUID;
// future articles/products tables will reference PriceRecord.ID (price_id) without coupling now.
type PriceRecord struct {
	ID                   string `json:"id" msgpack:"id"`
	Name                 string `json:"name" msgpack:"name"`
	Description          string `json:"description" msgpack:"description"`
	PriceType            string `json:"price_type" msgpack:"price_type"`
	Active               bool   `json:"active" msgpack:"active"`
	BillingInterval      string `json:"billing_interval,omitempty" msgpack:"billing_interval,omitempty"`
	BillingIntervalCount int    `json:"billing_interval_count,omitempty" msgpack:"billing_interval_count,omitempty"`
	AmountEURMinor       int64  `json:"amount_eur_minor" msgpack:"amount_eur_minor"`
	AmountGBPMinor       *int64 `json:"amount_gbp_minor,omitempty" msgpack:"amount_gbp_minor,omitempty"`
	AmountCHFMinor       *int64 `json:"amount_chf_minor,omitempty" msgpack:"amount_chf_minor,omitempty"`
	AutoConvert          bool   `json:"auto_convert" msgpack:"auto_convert"`
	RoundingPolicy       string `json:"rounding_policy" msgpack:"rounding_policy"`
	Version              int64  `json:"version" msgpack:"version"`
	DeactivatedAtMs      int64  `json:"deactivated_at_ms" msgpack:"deactivated_at_ms"`
	DeactivationReason   string `json:"deactivation_reason,omitempty" msgpack:"deactivation_reason,omitempty"`
	CreatedByUserID      int64  `json:"created_by_user_id" msgpack:"created_by_user_id"`
	UpdatedByUserID      int64  `json:"updated_by_user_id" msgpack:"updated_by_user_id"`
	CreatedAtMs          int64  `json:"created_at_ms" msgpack:"created_at_ms"`
	UpdatedAtMs          int64  `json:"updated_at_ms" msgpack:"updated_at_ms"`
}

// PricingMode returns the canonical pricing mode ("auto_convert" or "manual").
func (p PriceRecord) PricingMode() string {
	if p.AutoConvert {
		return PricingModeAutoConvert
	}
	return PricingModeManual
}

// ResolvedPrice represents a currency-specific resolved commercial price along with full
// FX provenance, margin separation, and rounding metadata.
type ResolvedPrice struct {
	PriceID              string                  `json:"price_id" msgpack:"price_id"`
	PriceVersion         int64                   `json:"price_version" msgpack:"price_version"`
	PriceType            string                  `json:"price_type" msgpack:"price_type"`
	BillingInterval      string                  `json:"billing_interval,omitempty" msgpack:"billing_interval,omitempty"`
	BillingIntervalCount int                     `json:"billing_interval_count,omitempty" msgpack:"billing_interval_count,omitempty"`
	Currency             string                  `json:"currency" msgpack:"currency"`
	PricingMode          string                  `json:"pricing_mode" msgpack:"pricing_mode"`
	AmountMinor          int64                   `json:"amount_minor" msgpack:"amount_minor"`
	UnroundedAmountMinor int64                   `json:"unrounded_amount_minor" msgpack:"unrounded_amount_minor"`
	OriginalEURMinor     int64                   `json:"original_eur_minor" msgpack:"original_eur_minor"`
	FXRateMicros         int64                   `json:"fx_rate_micros" msgpack:"fx_rate_micros"`
	FXObservationDate    string                  `json:"fx_observation_date,omitempty" msgpack:"fx_observation_date,omitempty"`
	FXRetrievedAtMs      int64                   `json:"fx_retrieved_at_ms,omitempty" msgpack:"fx_retrieved_at_ms,omitempty"`
	FXProvider           string                  `json:"fx_provider,omitempty" msgpack:"fx_provider,omitempty"`
	FXSource             string                  `json:"fx_source,omitempty" msgpack:"fx_source,omitempty"`
	FXIsBlended          bool                    `json:"fx_is_blended" msgpack:"fx_is_blended"`
	FXAttribution        []FXProviderAttribution `json:"fx_attribution,omitempty" msgpack:"fx_attribution,omitempty"`
	CommercialMarginBps  int64                   `json:"commercial_margin_bps" msgpack:"commercial_margin_bps"`
	RoundingPolicy       string                  `json:"rounding_policy" msgpack:"rounding_policy"`
	ResolvedAtMs         int64                   `json:"resolved_at_ms" msgpack:"resolved_at_ms"`
}

// AcceptedPriceSnapshot is the immutable financial commitment persisted when a customer accepts
// a checkout or subscription price. Future catalog edits or FX changes MUST NEVER alter an
// existing customer's accepted snapshot or recurring renewal price.
type AcceptedPriceSnapshot struct {
	PriceID              string                  `json:"price_id"`
	PriceVersion         int64                   `json:"price_version"`
	PriceType            string                  `json:"price_type"`
	BillingInterval      string                  `json:"billing_interval,omitempty"`
	BillingIntervalCount int                     `json:"billing_interval_count,omitempty"`
	AcceptedAmountMinor  int64                   `json:"accepted_amount_minor"`
	UnroundedAmountMinor int64                   `json:"unrounded_amount_minor"`
	Currency             string                  `json:"currency"`
	OriginalEURMinor     int64                   `json:"original_eur_minor"`
	FXRateMicros         int64                   `json:"fx_rate_micros"`
	FXObservationDate    string                  `json:"fx_observation_date,omitempty"`
	FXProvider           string                  `json:"fx_provider,omitempty"`
	FXSource             string                  `json:"fx_source,omitempty"`
	FXIsBlended          bool                    `json:"fx_is_blended"`
	FXAttribution        []FXProviderAttribution `json:"fx_attribution,omitempty"`
	CommercialMarginBps  int64                   `json:"commercial_margin_bps"`
	RoundingPolicy       string                  `json:"rounding_policy"`
	PricingMode          string                  `json:"pricing_mode"`
	AcceptedAtMs         int64                   `json:"accepted_at_ms"`
}

// PriceAuditEvent maps 1:1 to billing.price_audit_events (strictly append-only).
type PriceAuditEvent struct {
	ID            int64  `json:"id"`
	PriceID       string `json:"price_id"`
	ActorUserID   int64  `json:"actor_user_id"`
	Action        string `json:"action"`
	PreviousState string `json:"previous_state"`
	NewState      string `json:"new_state"`
	Reason        string `json:"reason,omitempty"`
	CreatedAtMs   int64  `json:"created_at_ms"`
}

// PriceCacheOutboxEvent maps 1:1 to billing.price_cache_outbox, persisted inside the same
// ACID transaction as billing.prices mutations to guarantee crash-safe Redis invalidation.
type PriceCacheOutboxEvent struct {
	ID            int64  `json:"id"`
	PriceID       string `json:"price_id"`
	PriceVersion  int64  `json:"price_version"`
	Action        string `json:"action"`
	CreatedAtMs   int64  `json:"created_at_ms"`
	ProcessedAtMs int64  `json:"processed_at_ms"`
	Attempts      int    `json:"attempts"`
	LastError     string `json:"last_error,omitempty"`
}

// AdminCreatePriceRequest creates a durable multi-currency price catalog entry (POST /admin/billing/prices/create).
// Admin identity is NEVER supplied in this payload; it is resolved strictly from authenticated context.
type AdminCreatePriceRequest struct {
	Name                 string `json:"name"`
	Description          string `json:"description,omitempty"`
	PriceType            string `json:"price_type"`
	BillingInterval      string `json:"billing_interval,omitempty"`
	BillingIntervalCount int    `json:"billing_interval_count,omitempty"`
	AmountEURMinor       int64  `json:"amount_eur_minor"`
	AmountGBPMinor       *int64 `json:"amount_gbp_minor,omitempty"`
	AmountCHFMinor       *int64 `json:"amount_chf_minor,omitempty"`
	AutoConvert          bool   `json:"auto_convert"`
	RoundingPolicy       string `json:"rounding_policy,omitempty"`
}

// Validate enforces strict server-side invariants for AdminCreatePriceRequest.
func (r AdminCreatePriceRequest) Validate() error {
	return validatePriceDefinition(
		r.Name,
		r.Description,
		r.PriceType,
		r.BillingInterval,
		r.BillingIntervalCount,
		r.AmountEURMinor,
		r.AmountGBPMinor,
		r.AmountCHFMinor,
		r.AutoConvert,
		r.RoundingPolicy,
	)
}

// AdminUpdatePriceRequest updates an existing price catalog entry (PUT /admin/billing/prices/update).
// Requires ExpectedVersion > 0 to enforce optimistic concurrency control (409 Conflict on drift).
type AdminUpdatePriceRequest struct {
	PriceID              string `json:"price_id"`
	ExpectedVersion      int64  `json:"expected_version"`
	Name                 string `json:"name"`
	Description          string `json:"description,omitempty"`
	PriceType            string `json:"price_type"`
	BillingInterval      string `json:"billing_interval,omitempty"`
	BillingIntervalCount int    `json:"billing_interval_count,omitempty"`
	AmountEURMinor       int64  `json:"amount_eur_minor"`
	AmountGBPMinor       *int64 `json:"amount_gbp_minor,omitempty"`
	AmountCHFMinor       *int64 `json:"amount_chf_minor,omitempty"`
	AutoConvert          bool   `json:"auto_convert"`
	RoundingPolicy       string `json:"rounding_policy,omitempty"`
	Reason               string `json:"reason,omitempty"`
}

// Validate enforces strict server-side invariants for AdminUpdatePriceRequest.
func (r AdminUpdatePriceRequest) Validate() error {
	if !IsValidPriceUUID(r.PriceID) {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Valid price_id UUID is required.", nil)
	}
	if r.ExpectedVersion <= 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "expected_version must be strictly positive for optimistic concurrency.", nil)
	}
	if len(r.Reason) > 255 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "reason exceeds maximum length (255).", nil)
	}
	return validatePriceDefinition(
		r.Name,
		r.Description,
		r.PriceType,
		r.BillingInterval,
		r.BillingIntervalCount,
		r.AmountEURMinor,
		r.AmountGBPMinor,
		r.AmountCHFMinor,
		r.AutoConvert,
		r.RoundingPolicy,
	)
}

// AdminGetPriceRequest reads a price by UUID and optionally previews its resolved commercial amount in Currency.
type AdminGetPriceRequest struct {
	PriceID  string `json:"price_id"`
	Currency string `json:"currency,omitempty"`
}

// Validate checks AdminGetPriceRequest.
func (r AdminGetPriceRequest) Validate() error {
	if !IsValidPriceUUID(r.PriceID) {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Valid price_id UUID is required.", nil)
	}
	if strings.TrimSpace(r.Currency) != "" && !IsSupportedCurrency(r.Currency) {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "currency must be EUR, GBP, or CHF.", nil)
	}
	return nil
}

// AdminDeactivatePriceRequest deactivates a catalog price so it can no longer be used for new purchases
// while preserving historical snapshots and existing customer subscriptions.
type AdminDeactivatePriceRequest struct {
	PriceID         string `json:"price_id"`
	ExpectedVersion int64  `json:"expected_version,omitempty"`
	Reason          string `json:"reason,omitempty"`
}

// Validate checks AdminDeactivatePriceRequest.
func (r AdminDeactivatePriceRequest) Validate() error {
	if !IsValidPriceUUID(r.PriceID) {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Valid price_id UUID is required.", nil)
	}
	if r.ExpectedVersion < 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "expected_version cannot be negative.", nil)
	}
	if len(r.Reason) > 255 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "reason exceeds maximum length (255).", nil)
	}
	return nil
}

// AdminListPricesRequest filters and paginates catalog prices via POST JSON body.
type AdminListPricesRequest struct {
	ActiveOnly *bool  `json:"active_only,omitempty"`
	PriceType  string `json:"price_type,omitempty"`
	Limit      int    `json:"limit,omitempty"`
	Offset     int    `json:"offset,omitempty"`
}

// Validate checks AdminListPricesRequest.
func (r AdminListPricesRequest) Validate() error {
	if strings.TrimSpace(r.PriceType) != "" && !IsValidPriceType(r.PriceType) {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "price_type must be one_time or subscription.", nil)
	}
	if r.Limit < 0 || r.Limit > 200 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "limit must be between 0 and 200.", nil)
	}
	if r.Offset < 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "offset cannot be negative.", nil)
	}
	return nil
}

// AdminPriceResponse returns an authoritative price catalog entry and optional resolved currency preview.
type AdminPriceResponse struct {
	Price    PriceRecord    `json:"price"`
	Resolved *ResolvedPrice `json:"resolved,omitempty"`
}

// AdminListPricesResponse wraps a paginated list of price catalog entries.
type AdminListPricesResponse struct {
	Prices []PriceRecord `json:"prices"`
	Count  int           `json:"count"`
}

func validatePriceDefinition(
	name, description, priceType, billingInterval string,
	billingIntervalCount int,
	amountEURMinor int64,
	amountGBPMinor, amountCHFMinor *int64,
	autoConvert bool,
	roundingPolicy string,
) error {
	trimmedName := strings.TrimSpace(name)
	if trimmedName == "" || len(trimmedName) > 128 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "name is required and must be <= 128 characters.", nil)
	}
	if len(description) > 512 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "description must be <= 512 characters.", nil)
	}

	pt := strings.ToLower(strings.TrimSpace(priceType))
	if !IsValidPriceType(pt) {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "price_type must be one_time or subscription.", nil)
	}

	bi := strings.ToLower(strings.TrimSpace(billingInterval))
	switch pt {
	case PriceTypeOneTime:
		if bi != "" || billingIntervalCount != 0 {
			return numan_error.NewAppError(
				http.StatusUnprocessableEntity,
				numan_error.CodeInvalidPayload,
				"one_time prices must not specify billing_interval or billing_interval_count.",
				nil,
			)
		}
	case PriceTypeSubscription:
		if !IsValidBillingInterval(bi) {
			return numan_error.NewAppError(
				http.StatusUnprocessableEntity,
				numan_error.CodeInvalidPayload,
				"subscription prices require billing_interval ('month' or 'year').",
				nil,
			)
		}
		if billingIntervalCount < 1 || billingIntervalCount > MaxBillingIntervalCount {
			return numan_error.NewAppError(
				http.StatusUnprocessableEntity,
				numan_error.CodeInvalidPayload,
				"subscription prices require billing_interval_count between 1 and 120.",
				nil,
			)
		}
	}

	if amountEURMinor <= 0 || amountEURMinor > MaxPriceAmountMinor {
		return numan_error.NewAppError(
			http.StatusUnprocessableEntity,
			numan_error.CodeInvalidPayload,
			"amount_eur_minor must be strictly positive and within safe bounds.",
			nil,
		)
	}

	if autoConvert {
		if amountGBPMinor != nil || amountCHFMinor != nil {
			return numan_error.NewAppError(
				http.StatusUnprocessableEntity,
				numan_error.CodeInvalidPayload,
				"Manual amount_gbp_minor and amount_chf_minor must be omitted (null) when auto_convert is true.",
				nil,
			)
		}
	} else {
		if amountGBPMinor != nil && (*amountGBPMinor <= 0 || *amountGBPMinor > MaxPriceAmountMinor) {
			return numan_error.NewAppError(
				http.StatusUnprocessableEntity,
				numan_error.CodeInvalidPayload,
				"amount_gbp_minor must be strictly positive when configured.",
				nil,
			)
		}
		if amountCHFMinor != nil && (*amountCHFMinor <= 0 || *amountCHFMinor > MaxPriceAmountMinor) {
			return numan_error.NewAppError(
				http.StatusUnprocessableEntity,
				numan_error.CodeInvalidPayload,
				"amount_chf_minor must be strictly positive when configured.",
				nil,
			)
		}
	}

	rp := strings.ToLower(strings.TrimSpace(roundingPolicy))
	if rp != "" && !IsValidRoundingPolicy(rp) {
		return numan_error.NewBadRequest(
			numan_error.CodeInvalidPayload,
			"rounding_policy must be one of half_up, ceil_99, ceil_95, or ceil_00.",
			nil,
		)
	}
	return nil
}
