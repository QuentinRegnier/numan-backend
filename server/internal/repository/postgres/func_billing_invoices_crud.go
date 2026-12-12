package postgres

import (
	"context"
	"database/sql"
	"net/http"
	"strings"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/billing_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	infradb "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/postgres"
)

const invoiceSelectCols = `
	id, invoice_number, fiscal_year, user_id, customer_ref_hash, customer_snapshot_json::text,
	payment_id, subscription_id, provider, external_ref_id, currency,
	net_amount_minor, vat_amount_minor, gross_amount_minor, vat_rate_bps,
	fx_rate_micros, eur_net_amount_minor, customer_country_code, oss_applied,
	franchise_applied, legal_mention, service_period_start_ms, service_period_end_ms,
	issued_at_ms, settled_at_ms, pdf_storage_key, pdf_sha256, archive_status,
	retention_until_ms, anonymized_at_ms, created_at_ms`

const creditNoteSelectCols = `
	id, credit_note_number, fiscal_year, original_invoice_id, user_id, payment_id,
	reason, currency, net_amount_minor, vat_amount_minor, gross_amount_minor,
	vat_rate_bps, fx_rate_micros, eur_net_amount_minor, customer_country_code,
	issued_at_ms, pdf_storage_key, pdf_sha256, archive_status,
	retention_until_ms, anonymized_at_ms, created_at_ms`

func scanInvoiceRow(scanner interface{ Scan(dest ...any) error }) (billing_models.InvoiceRecord, error) {
	var (
		rec   billing_models.InvoiceRecord
		uid   sql.NullInt64
		subID sql.NullInt64
	)
	err := scanner.Scan(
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
	)
	if err != nil {
		return billing_models.InvoiceRecord{}, err
	}
	rec.UserID = nullableInt64Ptr(uid)
	rec.SubscriptionID = nullableInt64Ptr(subID)
	return rec, nil
}

func scanCreditNoteRow(scanner interface{ Scan(dest ...any) error }) (billing_models.CreditNoteRecord, error) {
	var (
		rec   billing_models.CreditNoteRecord
		uid   sql.NullInt64
		payID sql.NullInt64
	)
	err := scanner.Scan(
		&rec.ID,
		&rec.CreditNoteNumber,
		&rec.FiscalYear,
		&rec.OriginalInvoiceID,
		&uid,
		&payID,
		&rec.Reason,
		&rec.Currency,
		&rec.NetAmountMinor,
		&rec.VATAmountMinor,
		&rec.GrossAmountMinor,
		&rec.VATRateBps,
		&rec.FXRateMicros,
		&rec.EURNetAmountMinor,
		&rec.CustomerCountryCode,
		&rec.IssuedAtMs,
		&rec.PDFStorageKey,
		&rec.PDFSHA256,
		&rec.ArchiveStatus,
		&rec.RetentionUntilMs,
		&rec.AnonymizedAtMs,
		&rec.CreatedAtMs,
	)
	if err != nil {
		return billing_models.CreditNoteRecord{}, err
	}
	rec.UserID = nullableInt64Ptr(uid)
	rec.PaymentID = nullableInt64Ptr(payID)
	return rec, nil
}

// FuncInsertInvoiceTx inserts an immutable invoice record inside the caller's ACID transaction.
func FuncInsertInvoiceTx(ctx context.Context, tx *sql.Tx, rec billing_models.InvoiceRecord) (billing_models.InvoiceRecord, error) {
	if tx == nil {
		return billing_models.InvoiceRecord{}, billingNilTxErr()
	}
	snapshot := strings.TrimSpace(rec.CustomerSnapshotJSON)
	if snapshot == "" {
		snapshot = "{}"
	}
	archiveStatus := strings.TrimSpace(rec.ArchiveStatus)
	if archiveStatus == "" {
		archiveStatus = billing_models.ArchiveStatusPending
	}
	const query = `
		INSERT INTO billing.invoices (
			invoice_number, fiscal_year, user_id, customer_ref_hash, customer_snapshot_json,
			payment_id, subscription_id, provider, external_ref_id, currency,
			net_amount_minor, vat_amount_minor, gross_amount_minor, vat_rate_bps,
			fx_rate_micros, eur_net_amount_minor, customer_country_code, oss_applied,
			franchise_applied, legal_mention, service_period_start_ms, service_period_end_ms,
			issued_at_ms, settled_at_ms, pdf_storage_key, pdf_sha256, archive_status,
			retention_until_ms, anonymized_at_ms, created_at_ms
		) VALUES (
			$1, $2, $3, $4, $5::jsonb,
			$6, $7, lower(trim($8)), trim($9), upper(trim($10)),
			$11, $12, $13, $14,
			$15, $16, upper(trim($17)), $18,
			$19, $20, $21, $22,
			$23, $24, $25, $26, $27,
			$28, 0, util.now_ms()
		)
		RETURNING ` + invoiceSelectCols

	row := tx.QueryRowContext(
		ctx,
		query,
		strings.TrimSpace(rec.InvoiceNumber),
		rec.FiscalYear,
		toSQLNullInt64(rec.UserID),
		strings.TrimSpace(rec.CustomerRefHash),
		snapshot,
		rec.PaymentID,
		toSQLNullInt64(rec.SubscriptionID),
		rec.Provider,
		rec.ExternalRefID,
		rec.Currency,
		rec.NetAmountMinor,
		rec.VATAmountMinor,
		rec.GrossAmountMinor,
		rec.VATRateBps,
		rec.FXRateMicros,
		rec.EURNetAmountMinor,
		rec.CustomerCountryCode,
		rec.OSSApplied,
		rec.FranchiseApplied,
		strings.TrimSpace(rec.LegalMention),
		rec.ServicePeriodStartMs,
		rec.ServicePeriodEndMs,
		rec.IssuedAtMs,
		rec.SettledAtMs,
		strings.TrimSpace(rec.PDFStorageKey),
		strings.TrimSpace(rec.PDFSHA256),
		archiveStatus,
		rec.RetentionUntilMs,
	)
	out, err := scanInvoiceRow(row)
	if err != nil {
		return billing_models.InvoiceRecord{}, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Failed to insert immutable billing invoice.",
			err,
		)
	}
	return out, nil
}

// FuncGetInvoiceByPaymentIDTx fetches an invoice by payment_id inside an ACID transaction.
func FuncGetInvoiceByPaymentIDTx(ctx context.Context, tx *sql.Tx, paymentID int64) (*billing_models.InvoiceRecord, error) {
	if tx == nil {
		return nil, billingNilTxErr()
	}
	const query = `
		SELECT ` + invoiceSelectCols + `
		FROM billing.invoices
		WHERE payment_id = $1
		LIMIT 1`

	out, err := scanInvoiceRow(tx.QueryRowContext(ctx, query, paymentID))
	if err != nil {
		if numan_error.Is(err, sql.ErrNoRows) {
			return nil, numan_error.NewNotFound(numan_error.CodeBillingInvoiceNotFound, "Invoice not found for payment.", err)
		}
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Failed to lookup invoice by payment_id.",
			err,
		)
	}
	return &out, nil
}

// FuncUpdateInvoiceArchivePG transitions archive metadata on a pending/failed invoice after MinIO Billing Vault write.
func FuncUpdateInvoiceArchivePG(ctx context.Context, invoiceID int64, storageKey, sha256Hex, archiveStatus string) error {
	if invoiceID <= 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Valid invoice_id is required.", nil)
	}
	db := infradb.WriteDB()
	if db == nil {
		return billingNilDBErr("write")
	}

	const query = `
		UPDATE billing.invoices
		SET pdf_storage_key = $2,
		    pdf_sha256 = $3,
		    archive_status = $4
		WHERE id = $1
		  AND archive_status IN ('pending', 'failed')`
	res, err := db.ExecContext(ctx, query, invoiceID, strings.TrimSpace(storageKey), strings.TrimSpace(sha256Hex), strings.TrimSpace(archiveStatus))
	if err != nil {
		if strings.Contains(err.Error(), "immutable") || strings.Contains(err.Error(), "cannot be modified") {
			return numan_error.NewConflict(numan_error.CodeBillingInvoiceImmutable, "Invoice archive metadata is already locked.", err)
		}
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Failed to update invoice archive metadata.",
			err,
		)
	}
	if res != nil {
		if affected, errRows := res.RowsAffected(); errRows == nil && affected == 0 {
			return numan_error.NewConflict(numan_error.CodeBillingInvoiceImmutable, "Invoice archive metadata is already locked or invoice not found.", nil)
		}
	}
	return nil
}

// FuncListPendingArchiveInvoicesPG returns invoices whose PDF archiving is still pending or failed.
func FuncListPendingArchiveInvoicesPG(ctx context.Context, limit int) ([]billing_models.InvoiceRecord, error) {
	if limit <= 0 || limit > 500 {
		limit = 50
	}
	db := infradb.WriteDB()
	if db == nil {
		return nil, billingNilDBErr("write")
	}

	const query = `
		SELECT ` + invoiceSelectCols + `
		FROM billing.invoices
		WHERE archive_status IN ('pending', 'failed')
		ORDER BY created_at_ms ASC, id ASC
		LIMIT $1`

	rows, err := db.QueryContext(ctx, query, limit)
	if err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Failed to list pending-archive invoices.",
			err,
		)
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil {
			numan_log.Warn(ctx).Err(closeErr).Dep(numan_log.DepPostgres).Msg("billing_pending_archive_invoices_rows_close_failed")
		}
	}()

	results := make([]billing_models.InvoiceRecord, 0)
	for rows.Next() {
		rec, scanErr := scanInvoiceRow(rows)
		if scanErr != nil {
			return nil, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Failed to scan pending-archive invoice.",
				scanErr,
			)
		}
		results = append(results, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Failed while iterating pending-archive invoices.",
			err,
		)
	}
	return results, nil
}

// FuncInsertCreditNoteTx inserts an immutable credit note (AVO-YYYY-XXXXXX) inside the caller's ACID tx.
func FuncInsertCreditNoteTx(ctx context.Context, tx *sql.Tx, rec billing_models.CreditNoteRecord) (billing_models.CreditNoteRecord, error) {
	if tx == nil {
		return billing_models.CreditNoteRecord{}, billingNilTxErr()
	}
	archiveStatus := strings.TrimSpace(rec.ArchiveStatus)
	if archiveStatus == "" {
		archiveStatus = billing_models.ArchiveStatusPending
	}
	const query = `
		INSERT INTO billing.credit_notes (
			credit_note_number, fiscal_year, original_invoice_id, user_id, payment_id,
			reason, currency, net_amount_minor, vat_amount_minor, gross_amount_minor,
			vat_rate_bps, fx_rate_micros, eur_net_amount_minor, customer_country_code,
			issued_at_ms, pdf_storage_key, pdf_sha256, archive_status,
			retention_until_ms, anonymized_at_ms, created_at_ms
		) VALUES (
			$1, $2, $3, $4, $5,
			$6, upper(trim($7)), $8, $9, $10,
			$11, $12, $13, upper(trim($14)),
			$15, $16, $17, $18,
			$19, 0, util.now_ms()
		)
		RETURNING ` + creditNoteSelectCols

	row := tx.QueryRowContext(
		ctx,
		query,
		strings.TrimSpace(rec.CreditNoteNumber),
		rec.FiscalYear,
		rec.OriginalInvoiceID,
		toSQLNullInt64(rec.UserID),
		toSQLNullInt64(rec.PaymentID),
		strings.TrimSpace(rec.Reason),
		rec.Currency,
		rec.NetAmountMinor,
		rec.VATAmountMinor,
		rec.GrossAmountMinor,
		rec.VATRateBps,
		rec.FXRateMicros,
		rec.EURNetAmountMinor,
		rec.CustomerCountryCode,
		rec.IssuedAtMs,
		strings.TrimSpace(rec.PDFStorageKey),
		strings.TrimSpace(rec.PDFSHA256),
		archiveStatus,
		rec.RetentionUntilMs,
	)
	out, err := scanCreditNoteRow(row)
	if err != nil {
		return billing_models.CreditNoteRecord{}, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Failed to insert immutable billing credit note.",
			err,
		)
	}
	return out, nil
}

// FuncUpdateCreditNoteArchivePG transitions archive metadata on a pending/failed credit note after MinIO Billing Vault write.
func FuncUpdateCreditNoteArchivePG(ctx context.Context, creditNoteID int64, storageKey, sha256Hex, archiveStatus string) error {
	if creditNoteID <= 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Valid credit_note_id is required.", nil)
	}
	db := infradb.WriteDB()
	if db == nil {
		return billingNilDBErr("write")
	}

	const query = `
		UPDATE billing.credit_notes
		SET pdf_storage_key = $2,
		    pdf_sha256 = $3,
		    archive_status = $4
		WHERE id = $1
		  AND archive_status IN ('pending', 'failed')`
	res, err := db.ExecContext(ctx, query, creditNoteID, strings.TrimSpace(storageKey), strings.TrimSpace(sha256Hex), strings.TrimSpace(archiveStatus))
	if err != nil {
		if strings.Contains(err.Error(), "immutable") || strings.Contains(err.Error(), "cannot be modified") {
			return numan_error.NewConflict(numan_error.CodeBillingInvoiceImmutable, "Credit note archive metadata is already locked.", err)
		}
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Failed to update credit note archive metadata.",
			err,
		)
	}
	if res != nil {
		if affected, errRows := res.RowsAffected(); errRows == nil && affected == 0 {
			return numan_error.NewConflict(numan_error.CodeBillingInvoiceImmutable, "Credit note archive metadata is already locked or credit note not found.", nil)
		}
	}
	return nil
}

// FuncGetCreditNoteByOriginalInvoiceIDTx fetches an existing credit note linked to originalInvoiceID inside tx.
func FuncGetCreditNoteByOriginalInvoiceIDTx(ctx context.Context, tx *sql.Tx, originalInvoiceID int64) (*billing_models.CreditNoteRecord, error) {
	if tx == nil {
		return nil, billingNilTxErr()
	}
	const query = `
		SELECT ` + creditNoteSelectCols + `
		FROM billing.credit_notes
		WHERE original_invoice_id = $1
		ORDER BY id ASC
		LIMIT 1`

	out, err := scanCreditNoteRow(tx.QueryRowContext(ctx, query, originalInvoiceID))
	if err != nil {
		if numan_error.Is(err, sql.ErrNoRows) {
			return nil, numan_error.NewNotFound(numan_error.CodeBillingInvoiceNotFound, "Credit note not found for original invoice.", err)
		}
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Failed to lookup credit note by original_invoice_id.",
			err,
		)
	}
	return &out, nil
}

// FuncSumCreditedAmountByInvoiceTx returns the cumulative positive minor amount already credited
// against originalInvoiceID across all partial or full credit notes inside tx.
func FuncSumCreditedAmountByInvoiceTx(ctx context.Context, tx *sql.Tx, originalInvoiceID int64) (int64, error) {
	if tx == nil {
		return 0, billingNilTxErr()
	}
	const query = `
		SELECT COALESCE(SUM(ABS(gross_amount_minor)), 0)::bigint
		FROM billing.credit_notes
		WHERE original_invoice_id = $1`

	var total int64
	if err := tx.QueryRowContext(ctx, query, originalInvoiceID).Scan(&total); err != nil {
		return 0, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Failed to sum credited amount for original invoice.",
			err,
		)
	}
	return total, nil
}

// FuncListPendingArchiveCreditNotesPG returns credit notes whose PDF archiving is still pending or failed.
func FuncListPendingArchiveCreditNotesPG(ctx context.Context, limit int) ([]billing_models.CreditNoteRecord, error) {
	if limit <= 0 || limit > 500 {
		limit = 50
	}
	db := infradb.WriteDB()
	if db == nil {
		return nil, billingNilDBErr("write")
	}

	const query = `
		SELECT ` + creditNoteSelectCols + `
		FROM billing.credit_notes
		WHERE archive_status IN ('pending', 'failed')
		ORDER BY created_at_ms ASC, id ASC
		LIMIT $1`

	rows, err := db.QueryContext(ctx, query, limit)
	if err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Failed to list pending-archive credit notes.",
			err,
		)
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil {
			numan_log.Warn(ctx).Err(closeErr).Dep(numan_log.DepPostgres).Msg("billing_pending_archive_credit_notes_rows_close_failed")
		}
	}()

	results := make([]billing_models.CreditNoteRecord, 0)
	for rows.Next() {
		rec, scanErr := scanCreditNoteRow(rows)
		if scanErr != nil {
			return nil, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Failed to scan pending-archive credit note.",
				scanErr,
			)
		}
		results = append(results, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Failed while iterating pending-archive credit notes.",
			err,
		)
	}
	return results, nil
}

// FuncGetCreditNoteByIDPG fetches an immutable credit note by primary ID for owner-verified PDF download.
func FuncGetCreditNoteByIDPG(ctx context.Context, creditNoteID int64) (*billing_models.CreditNoteRecord, error) {
	if creditNoteID <= 0 {
		return nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Valid credit_note_id is required.", nil)
	}
	db := infradb.WriteDB()
	if db == nil {
		return nil, billingNilDBErr("write")
	}

	const query = `
		SELECT ` + creditNoteSelectCols + `
		FROM billing.credit_notes
		WHERE id = $1
		LIMIT 1`

	out, err := scanCreditNoteRow(db.QueryRowContext(ctx, query, creditNoteID))
	if err != nil {
		if numan_error.Is(err, sql.ErrNoRows) {
			return nil, numan_error.NewNotFound(numan_error.CodeBillingInvoiceNotFound, "Credit note not found.", err)
		}
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Failed to fetch billing credit note by ID.",
			err,
		)
	}
	return &out, nil
}
