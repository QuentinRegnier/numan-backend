package postgres

import (
	"context"
	"database/sql"
	"net/http"
	"strings"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/billing_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	infradb "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/postgres"
)

// FuncUpsertVATRatePG inserts or updates a versioned VAT rate record on the Primary writer pool.
func FuncUpsertVATRatePG(ctx context.Context, rate billing_models.VATRateRecord) (billing_models.VATRateRecord, error) {
	cc := strings.ToUpper(strings.TrimSpace(rate.CountryCode))
	rt := strings.ToLower(strings.TrimSpace(rate.RateType))
	if !billing_models.IsValidISO2Country(cc) || rt == "" || rate.EffectiveFromMs <= 0 {
		return billing_models.VATRateRecord{}, numan_error.NewBadRequest(
			numan_error.CodeInvalidPayload,
			"Valid country_code, rate_type, and effective_from_ms are required.",
			nil,
		)
	}
	db := infradb.WriteDB()
	if db == nil {
		return billing_models.VATRateRecord{}, billingNilDBErr("write")
	}

	const query = `
		INSERT INTO billing.vat_rates (
			country_code, rate_bps, rate_type, effective_from_ms, effective_to_ms, legislation_ref, created_at_ms
		) VALUES ($1, $2, $3, $4, $5, $6, util.now_ms())
		ON CONFLICT (country_code, rate_type, effective_from_ms) DO UPDATE
		SET rate_bps = EXCLUDED.rate_bps,
		    effective_to_ms = EXCLUDED.effective_to_ms,
		    legislation_ref = EXCLUDED.legislation_ref
		RETURNING id, country_code, rate_bps, rate_type, effective_from_ms, effective_to_ms, legislation_ref, created_at_ms`

	var (
		out         billing_models.VATRateRecord
		effectiveTo sql.NullInt64
	)
	row := db.QueryRowContext(
		ctx,
		query,
		cc,
		rate.RateBps,
		rt,
		rate.EffectiveFromMs,
		toSQLNullInt64(rate.EffectiveToMs),
		strings.TrimSpace(rate.LegislationRef),
	)
	if err := row.Scan(
		&out.ID,
		&out.CountryCode,
		&out.RateBps,
		&out.RateType,
		&out.EffectiveFromMs,
		&effectiveTo,
		&out.LegislationRef,
		&out.CreatedAtMs,
	); err != nil {
		return billing_models.VATRateRecord{}, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Failed to upsert billing VAT rate.",
			err,
		)
	}
	out.EffectiveToMs = nullableInt64Ptr(effectiveTo)
	return out, nil
}

// FuncGetLatestFXRatePG fetches the most recent FX rate on or before effectiveDate (YYYY-MM-DD) across providers.
func FuncGetLatestFXRatePG(ctx context.Context, baseCurrency, quoteCurrency, effectiveDate string) (*billing_models.FXRateRecord, error) {
	return FuncGetLatestFXRateByProviderPG(ctx, baseCurrency, quoteCurrency, effectiveDate, "")
}

// FuncGetLatestFXRateByProviderPG fetches the most recent FX rate on or before effectiveDate (YYYY-MM-DD),
// optionally restricted to an exact provider key (e.g. "frankfurter_v2_blended" or "frankfurter_v2_ecb")
// so commercial blended rates and official provider-specific rates are never silently substituted.
func FuncGetLatestFXRateByProviderPG(ctx context.Context, baseCurrency, quoteCurrency, effectiveDate, provider string) (*billing_models.FXRateRecord, error) {
	base := strings.ToUpper(strings.TrimSpace(baseCurrency))
	quote := strings.ToUpper(strings.TrimSpace(quoteCurrency))
	dateStr := strings.TrimSpace(effectiveDate)
	prov := strings.TrimSpace(provider)
	if !billing_models.IsSupportedCurrency(base) || !billing_models.IsSupportedCurrency(quote) {
		return nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Supported base and quote currencies are required.", nil)
	}
	db := infradb.ReadDB()
	if db == nil {
		return nil, billingNilDBErr("read")
	}

	const query = `
		SELECT id, base_currency, quote_currency, rate_micros, effective_date, source,
		       provider, series_key, is_blended, attribution_json::text, retrieved_at_ms, rounding_rule, created_at_ms
		FROM billing.fx_rates
		WHERE base_currency = $1
		  AND quote_currency = $2
		  AND ($3 = '' OR effective_date <= $3)
		  AND ($4 = '' OR provider = $4)
		ORDER BY effective_date DESC, id DESC
		LIMIT 1`

	var out billing_models.FXRateRecord
	row := db.QueryRowContext(ctx, query, base, quote, dateStr, prov)
	if err := row.Scan(
		&out.ID,
		&out.BaseCurrency,
		&out.QuoteCurrency,
		&out.RateMicros,
		&out.EffectiveDate,
		&out.Source,
		&out.Provider,
		&out.SeriesKey,
		&out.IsBlended,
		&out.AttributionJSON,
		&out.RetrievedAtMs,
		&out.RoundingRule,
		&out.CreatedAtMs,
	); err != nil {
		if numan_error.Is(err, sql.ErrNoRows) {
			return nil, numan_error.NewNotFound(numan_error.CodeNotFound, "FX rate not found.", err)
		}
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Failed to query billing FX rate.",
			err,
		)
	}
	return &out, nil
}

// FuncUpsertFXRatePG inserts or updates a reproducible integer FX rate on the Primary writer pool.
// Scopes uniqueness by (base_currency, quote_currency, effective_date, provider) so blended and
// official provider-specific rates coexist on the same date while supporting upstream rate revisions.
func FuncUpsertFXRatePG(ctx context.Context, rate billing_models.FXRateRecord) (billing_models.FXRateRecord, error) {
	base := strings.ToUpper(strings.TrimSpace(rate.BaseCurrency))
	quote := strings.ToUpper(strings.TrimSpace(rate.QuoteCurrency))
	dateStr := strings.TrimSpace(rate.EffectiveDate)
	if !billing_models.IsSupportedCurrency(base) || !billing_models.IsSupportedCurrency(quote) || rate.RateMicros <= 0 || dateStr == "" {
		return billing_models.FXRateRecord{}, numan_error.NewBadRequest(
			numan_error.CodeInvalidPayload,
			"Valid base_currency, quote_currency, rate_micros, and effective_date are required.",
			nil,
		)
	}
	db := infradb.WriteDB()
	if db == nil {
		return billing_models.FXRateRecord{}, billingNilDBErr("write")
	}

	provider := strings.TrimSpace(rate.Provider)
	if provider == "" {
		provider = strings.TrimSpace(rate.Source)
	}
	if provider == "" {
		provider = billing_models.FXProviderFrankfurterBlended
	}
	source := strings.TrimSpace(rate.Source)
	if source == "" {
		source = "frankfurter"
	}
	roundingRule := strings.TrimSpace(rate.RoundingRule)
	if roundingRule == "" {
		roundingRule = "half_up_integer_micros"
	}
	attributionJSON := strings.TrimSpace(rate.AttributionJSON)
	if attributionJSON == "" {
		attributionJSON = "[]"
	}

	const query = `
		INSERT INTO billing.fx_rates (
			base_currency, quote_currency, rate_micros, effective_date, source,
			provider, series_key, is_blended, attribution_json, retrieved_at_ms, rounding_rule, created_at_ms
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9::jsonb, $10, $11, util.now_ms())
		ON CONFLICT (base_currency, quote_currency, effective_date, provider) DO UPDATE
		SET rate_micros = EXCLUDED.rate_micros,
		    source = EXCLUDED.source,
		    series_key = EXCLUDED.series_key,
		    is_blended = EXCLUDED.is_blended,
		    attribution_json = EXCLUDED.attribution_json,
		    retrieved_at_ms = CASE WHEN EXCLUDED.retrieved_at_ms > 0 THEN EXCLUDED.retrieved_at_ms ELSE billing.fx_rates.retrieved_at_ms END,
		    rounding_rule = EXCLUDED.rounding_rule
		RETURNING id, base_currency, quote_currency, rate_micros, effective_date, source,
		          provider, series_key, is_blended, attribution_json::text, retrieved_at_ms, rounding_rule, created_at_ms`

	var out billing_models.FXRateRecord
	row := db.QueryRowContext(
		ctx,
		query,
		base,
		quote,
		rate.RateMicros,
		dateStr,
		source,
		provider,
		strings.TrimSpace(rate.SeriesKey),
		rate.IsBlended,
		attributionJSON,
		rate.RetrievedAtMs,
		roundingRule,
	)
	if err := row.Scan(
		&out.ID,
		&out.BaseCurrency,
		&out.QuoteCurrency,
		&out.RateMicros,
		&out.EffectiveDate,
		&out.Source,
		&out.Provider,
		&out.SeriesKey,
		&out.IsBlended,
		&out.AttributionJSON,
		&out.RetrievedAtMs,
		&out.RoundingRule,
		&out.CreatedAtMs,
	); err != nil {
		return billing_models.FXRateRecord{}, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Failed to upsert billing FX rate.",
			err,
		)
	}
	return out, nil
}
