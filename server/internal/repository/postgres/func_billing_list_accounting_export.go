package postgres

import (
	"context"
	"net/http"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/billing_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	infradb "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/postgres"
)

// FuncListAccountingExportPG returns auditable OSS / French e-reporting ledger rows for [startMs, endMs).
func FuncListAccountingExportPG(ctx context.Context, startMs, endMs int64, ossOnly bool) ([]billing_models.AccountingExportRow, error) {
	if startMs <= 0 || endMs <= startMs {
		return nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Valid export time range [start_ms, end_ms) is required.", nil)
	}
	db := infradb.ReadDB()
	if db == nil {
		return nil, billingNilDBErr("read")
	}

	query := "SELECT * FROM billing.func_list_accounting_export($1, $2, $3)"
	rows, err := db.QueryContext(ctx, query, startMs, endMs, ossOnly)
	if err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Failed to query billing accounting export.",
			err,
		)
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil {
			numan_log.Warn(ctx).Err(closeErr).Dep(numan_log.DepPostgres).Msg("billing_accounting_export_rows_close_failed")
		}
	}()

	results := make([]billing_models.AccountingExportRow, 0)
	for rows.Next() {
		var row billing_models.AccountingExportRow
		if scanErr := rows.Scan(
			&row.DocumentType,
			&row.DocumentNumber,
			&row.OriginalInvoiceRef,
			&row.SettledAtMs,
			&row.IssuedAtMs,
			&row.Currency,
			&row.NetAmountMinor,
			&row.VATAmountMinor,
			&row.VATRateBps,
			&row.GrossAmountMinor,
			&row.FXRateMicros,
			&row.EURNetAmountMinor,
			&row.CustomerCountryCode,
			&row.OSSApplied,
			&row.FranchiseApplied,
			&row.Provider,
			&row.ExternalRefID,
		); scanErr != nil {
			return nil, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Failed to scan billing accounting export row.",
				scanErr,
			)
		}
		results = append(results, row)
	}
	if err := rows.Err(); err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Failed while iterating billing accounting export.",
			err,
		)
	}
	return results, nil
}
