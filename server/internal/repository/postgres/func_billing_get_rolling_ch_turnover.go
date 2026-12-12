package postgres

import (
	"context"
	"net/http"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	infradb "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/postgres"
)

// FuncGetRollingCHTurnoverPG returns rolling annual turnover in CHF minor units for Swiss VAT threshold monitoring.
func FuncGetRollingCHTurnoverPG(ctx context.Context, year int) (int64, error) {
	if year < 2020 || year > 2100 {
		return 0, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Invalid fiscal year.", nil)
	}
	db := infradb.ReadDB()
	if db == nil {
		return 0, billingNilDBErr("read")
	}

	var currentYearCHFMinor int64
	query := "SELECT * FROM billing.func_get_rolling_ch_turnover_chf($1)"
	row := db.QueryRowContext(ctx, query, year)
	if err := row.Scan(&currentYearCHFMinor); err != nil {
		return 0, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Failed to compute rolling Swiss turnover.",
			err,
		)
	}
	return currentYearCHFMinor, nil
}
