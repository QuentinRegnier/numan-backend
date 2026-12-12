package postgres

import (
	"context"
	"database/sql"
	"net/http"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/billing_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	infradb "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/postgres"
)

// FuncListUserInvoicesPG returns a paginated slice of invoices belonging to userID.
func FuncListUserInvoicesPG(ctx context.Context, userID int64, limit, offset int) ([]billing_models.InvoiceRecord, error) {
	if userID <= 0 {
		return nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Valid user_id is required.", nil)
	}
	if limit <= 0 {
		limit = 20
	}
	if limit > 100 {
		limit = 100
	}
	if offset < 0 {
		offset = 0
	}
	db := infradb.ReadDB()
	if db == nil {
		return nil, billingNilDBErr("read")
	}

	query := "SELECT * FROM billing.func_list_user_invoices($1, $2, $3)"
	rows, err := db.QueryContext(ctx, query, userID, limit, offset)
	if err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Failed to list user invoices.",
			err,
		)
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil {
			numan_log.Warn(ctx).Err(closeErr).Dep(numan_log.DepPostgres).Msg("billing_list_user_invoices_rows_close_failed")
		}
	}()

	results := make([]billing_models.InvoiceRecord, 0)
	for rows.Next() {
		var (
			rec   billing_models.InvoiceRecord
			uid   sql.NullInt64
			subID sql.NullInt64
		)
		if scanErr := rows.Scan(
			&rec.ID,
			&rec.InvoiceNumber,
			&rec.FiscalYear,
			&uid,
			&rec.CustomerRefHash,
			&rec.CustomerSnapshotJSON,
			&rec.PaymentID,
			&subID,
			&rec.Provider,
			&rec.ExternalRefID,
			&rec.Currency,
			&rec.NetAmountMinor,
			&rec.VATAmountMinor,
			&rec.GrossAmountMinor,
			&rec.VATRateBps,
			&rec.FXRateMicros,
			&rec.EURNetAmountMinor,
			&rec.CustomerCountryCode,
			&rec.OSSApplied,
			&rec.FranchiseApplied,
			&rec.LegalMention,
			&rec.ServicePeriodStartMs,
			&rec.ServicePeriodEndMs,
			&rec.IssuedAtMs,
			&rec.SettledAtMs,
			&rec.PDFStorageKey,
			&rec.PDFSHA256,
			&rec.ArchiveStatus,
			&rec.RetentionUntilMs,
			&rec.AnonymizedAtMs,
			&rec.CreatedAtMs,
		); scanErr != nil {
			return nil, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Failed to scan user invoice row.",
				scanErr,
			)
		}
		rec.UserID = nullableInt64Ptr(uid)
		rec.SubscriptionID = nullableInt64Ptr(subID)
		results = append(results, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Failed while iterating user invoices.",
			err,
		)
	}
	return results, nil
}
