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

// FuncGetActiveVATRatePG resolves the versioned VAT rate active for (countryCode, rateType) at atMs.
func FuncGetActiveVATRatePG(ctx context.Context, countryCode, rateType string, atMs int64) (*billing_models.VATRateRecord, error) {
	cc := strings.ToUpper(strings.TrimSpace(countryCode))
	rt := strings.ToLower(strings.TrimSpace(rateType))
	if !billing_models.IsValidISO2Country(cc) || rt == "" {
		return nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Valid country_code and rate_type are required.", nil)
	}
	db := infradb.ReadDB()
	if db == nil {
		return nil, billingNilDBErr("read")
	}

	var (
		rec         billing_models.VATRateRecord
		effectiveTo sql.NullInt64
	)
	query := "SELECT * FROM billing.func_get_active_vat_rate($1, $2, $3)"
	row := db.QueryRowContext(ctx, query, cc, rt, atMs)
	if err := row.Scan(
		&rec.ID,
		&rec.CountryCode,
		&rec.RateBps,
		&rec.RateType,
		&rec.EffectiveFromMs,
		&effectiveTo,
		&rec.LegislationRef,
		&rec.CreatedAtMs,
	); err != nil {
		if numan_error.Is(err, sql.ErrNoRows) {
			return nil, numan_error.NewNotFound(numan_error.CodeNotFound, "Active VAT rate not found.", err)
		}
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Failed to resolve active VAT rate.",
			err,
		)
	}
	rec.EffectiveToMs = nullableInt64Ptr(effectiveTo)
	return &rec, nil
}
