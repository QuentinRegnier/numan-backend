package postgres

import (
	"context"
	"net/http"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	infradb "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/postgres"
)

// FuncGetRollingEUCrossBorderNetPG returns EU cross-border B2C net revenue (excluding FR)
// for fiscal year `year` and `year - 1` in EUR integer minor units.
func FuncGetRollingEUCrossBorderNetPG(ctx context.Context, year int) (currentYearEURMinor int64, prevYearEURMinor int64, err error) {
	if year < 2020 || year > 2100 {
		return 0, 0, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Invalid fiscal year.", nil)
	}
	db := infradb.ReadDB()
	if db == nil {
		return 0, 0, billingNilDBErr("read")
	}

	query := "SELECT * FROM billing.func_get_rolling_eu_crossborder_eur_net($1)"
	row := db.QueryRowContext(ctx, query, year)
	if errScan := row.Scan(&currentYearEURMinor, &prevYearEURMinor); errScan != nil {
		return 0, 0, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Failed to compute rolling EU cross-border net revenue.",
			errScan,
		)
	}
	return currentYearEURMinor, prevYearEURMinor, nil
}
