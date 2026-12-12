package postgres

import (
	"context"
	"database/sql"
	"net/http"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/billing_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	infradb "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/postgres"
)

// FuncGetInvoiceByIDPG fetches a single immutable invoice record by ID.
func FuncGetInvoiceByIDPG(ctx context.Context, invoiceID int64) (*billing_models.InvoiceRecord, error) {
	if invoiceID <= 0 {
		return nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Valid invoice_id is required.", nil)
	}
	db := infradb.ReadDB()
	if db == nil {
		return nil, billingNilDBErr("read")
	}

	var (
		rec   billing_models.InvoiceRecord
		uid   sql.NullInt64
		subID sql.NullInt64
	)
	query := "SELECT * FROM billing.func_get_invoice_by_id($1)"
	row := db.QueryRowContext(ctx, query, invoiceID)
	if err := row.Scan(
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
	); err != nil {
		if numan_error.Is(err, sql.ErrNoRows) {
			return nil, numan_error.NewNotFound(
				numan_error.CodeBillingInvoiceNotFound,
				"Invoice not found.",
				err,
			)
		}
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Failed to fetch invoice by ID.",
			err,
		)
	}
	rec.UserID = nullableInt64Ptr(uid)
	rec.SubscriptionID = nullableInt64Ptr(subID)
	return &rec, nil
}
