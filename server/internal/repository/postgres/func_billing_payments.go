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
	"github.com/lib/pq"
)

const paymentSelectCols = `
	id, user_id, subscription_id, checkout_id, provider, external_payment_ref, idempotency_key,
	status, currency, net_amount_minor, vat_amount_minor, gross_amount_minor,
	vat_rate_bps, fx_rate_micros, eur_net_amount_minor, tax_country_code,
	bank_country_code, iban_hash, failure_reason, failure_recoverable,
	settled_at_ms, created_at_ms, updated_at_ms`

func scanPaymentRow(scanner interface{ Scan(dest ...any) error }) (billing_models.PaymentRecord, error) {
	var (
		rec        billing_models.PaymentRecord
		uid        sql.NullInt64
		subID      sql.NullInt64
		checkoutID sql.NullInt64
	)
	err := scanner.Scan(
		&rec.ID,
		&uid,
		&subID,
		&checkoutID,
		&rec.Provider,
		&rec.ExternalPaymentRef,
		&rec.IdempotencyKey,
		&rec.Status,
		&rec.Currency,
		&rec.NetAmountMinor,
		&rec.VATAmountMinor,
		&rec.GrossAmountMinor,
		&rec.VATRateBps,
		&rec.FXRateMicros,
		&rec.EURNetAmountMinor,
		&rec.TaxCountryCode,
		&rec.BankCountryCode,
		&rec.IBANHash,
		&rec.FailureReason,
		&rec.FailureRecoverable,
		&rec.SettledAtMs,
		&rec.CreatedAtMs,
		&rec.UpdatedAtMs,
	)
	if err != nil {
		return billing_models.PaymentRecord{}, err
	}
	rec.UserID = nullableInt64Ptr(uid)
	rec.SubscriptionID = nullableInt64Ptr(subID)
	rec.CheckoutID = nullableInt64Ptr(checkoutID)
	return rec, nil
}

// FuncUpsertPaymentTx inserts or updates a payment record by (provider, external_payment_ref) inside tx.
func FuncUpsertPaymentTx(ctx context.Context, tx *sql.Tx, rec billing_models.PaymentRecord) (billing_models.PaymentRecord, error) {
	if tx == nil {
		return billing_models.PaymentRecord{}, billingNilTxErr()
	}
	const query = `
		INSERT INTO billing.payments (
			user_id, subscription_id, checkout_id, provider, external_payment_ref, idempotency_key,
			status, currency, net_amount_minor, vat_amount_minor, gross_amount_minor,
			vat_rate_bps, fx_rate_micros, eur_net_amount_minor, tax_country_code,
			bank_country_code, iban_hash, failure_reason, failure_recoverable,
			settled_at_ms, created_at_ms, updated_at_ms
		) VALUES (
			$1, $2, $3, lower(trim($4)), trim($5), trim($6),
			trim($7), upper(trim($8)), $9, $10, $11,
			$12, $13, $14, upper(trim($15)),
			upper(trim($16)), trim($17), $18, $19,
			$20, util.now_ms(), util.now_ms()
		)
		ON CONFLICT (provider, external_payment_ref) DO UPDATE
		SET user_id = COALESCE(EXCLUDED.user_id, billing.payments.user_id),
		    subscription_id = COALESCE(EXCLUDED.subscription_id, billing.payments.subscription_id),
		    checkout_id = COALESCE(EXCLUDED.checkout_id, billing.payments.checkout_id),
		    idempotency_key = COALESCE(NULLIF(EXCLUDED.idempotency_key, ''), billing.payments.idempotency_key),
		    status = EXCLUDED.status,
		    net_amount_minor = CASE WHEN billing.payments.status IN ('initiated', 'pending_settlement') AND EXCLUDED.gross_amount_minor > 0 THEN EXCLUDED.net_amount_minor ELSE billing.payments.net_amount_minor END,
		    vat_amount_minor = CASE WHEN billing.payments.status IN ('initiated', 'pending_settlement') AND EXCLUDED.gross_amount_minor > 0 THEN EXCLUDED.vat_amount_minor ELSE billing.payments.vat_amount_minor END,
		    gross_amount_minor = CASE WHEN billing.payments.status IN ('initiated', 'pending_settlement') AND EXCLUDED.gross_amount_minor > 0 THEN EXCLUDED.gross_amount_minor ELSE billing.payments.gross_amount_minor END,
		    vat_rate_bps = CASE WHEN billing.payments.status IN ('initiated', 'pending_settlement') AND EXCLUDED.gross_amount_minor > 0 THEN EXCLUDED.vat_rate_bps ELSE billing.payments.vat_rate_bps END,
		    fx_rate_micros = CASE WHEN billing.payments.status IN ('initiated', 'pending_settlement') AND EXCLUDED.fx_rate_micros > 0 THEN EXCLUDED.fx_rate_micros ELSE billing.payments.fx_rate_micros END,
		    eur_net_amount_minor = CASE WHEN billing.payments.status IN ('initiated', 'pending_settlement') AND EXCLUDED.eur_net_amount_minor > 0 THEN EXCLUDED.eur_net_amount_minor ELSE billing.payments.eur_net_amount_minor END,
		    tax_country_code = CASE WHEN billing.payments.status IN ('initiated', 'pending_settlement') AND EXCLUDED.tax_country_code <> '' THEN EXCLUDED.tax_country_code ELSE billing.payments.tax_country_code END,
		    bank_country_code = COALESCE(NULLIF(EXCLUDED.bank_country_code, ''), billing.payments.bank_country_code),
		    iban_hash = COALESCE(NULLIF(EXCLUDED.iban_hash, ''), billing.payments.iban_hash),
		    failure_reason = CASE WHEN EXCLUDED.status = 'settled' THEN '' WHEN EXCLUDED.failure_reason <> '' THEN EXCLUDED.failure_reason ELSE billing.payments.failure_reason END,
		    failure_recoverable = CASE WHEN EXCLUDED.status = 'settled' THEN false WHEN EXCLUDED.status = 'failed' THEN EXCLUDED.failure_recoverable ELSE billing.payments.failure_recoverable END,
		    settled_at_ms = CASE WHEN EXCLUDED.settled_at_ms > 0 THEN EXCLUDED.settled_at_ms ELSE billing.payments.settled_at_ms END,
		    updated_at_ms = util.now_ms()
		RETURNING ` + paymentSelectCols

	row := tx.QueryRowContext(
		ctx,
		query,
		toSQLNullInt64(rec.UserID),
		toSQLNullInt64(rec.SubscriptionID),
		toSQLNullInt64(rec.CheckoutID),
		rec.Provider,
		rec.ExternalPaymentRef,
		strings.TrimSpace(rec.IdempotencyKey),
		rec.Status,
		rec.Currency,
		rec.NetAmountMinor,
		rec.VATAmountMinor,
		rec.GrossAmountMinor,
		rec.VATRateBps,
		rec.FXRateMicros,
		rec.EURNetAmountMinor,
		rec.TaxCountryCode,
		rec.BankCountryCode,
		rec.IBANHash,
		strings.TrimSpace(rec.FailureReason),
		rec.FailureRecoverable,
		rec.SettledAtMs,
	)
	out, err := scanPaymentRow(row)
	if err != nil {
		return billing_models.PaymentRecord{}, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Failed to upsert billing payment.",
			err,
		)
	}
	return out, nil
}

// FuncGetPaymentByExternalRefTx fetches and row-locks a payment by (provider, externalPaymentRef) inside tx.
func FuncGetPaymentByExternalRefTx(ctx context.Context, tx *sql.Tx, provider, externalPaymentRef string) (*billing_models.PaymentRecord, error) {
	if tx == nil {
		return nil, billingNilTxErr()
	}
	const query = `
		SELECT ` + paymentSelectCols + `
		FROM billing.payments
		WHERE provider = lower(trim($1))
		  AND external_payment_ref = trim($2)
		LIMIT 1
		FOR UPDATE`

	out, err := scanPaymentRow(tx.QueryRowContext(ctx, query, provider, externalPaymentRef))
	if err != nil {
		if numan_error.Is(err, sql.ErrNoRows) {
			return nil, numan_error.NewNotFound(numan_error.CodeNotFound, "Billing payment not found.", err)
		}
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Failed to fetch billing payment by external reference.",
			err,
		)
	}
	return &out, nil
}

// FuncGetPaymentByIDPG fetches a payment record by primary ID from the authoritative write primary.
func FuncGetPaymentByIDPG(ctx context.Context, paymentID int64) (*billing_models.PaymentRecord, error) {
	if paymentID <= 0 {
		return nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Valid payment_id is required.", nil)
	}
	db := infradb.WriteDB()
	if db == nil {
		return nil, billingNilDBErr("write")
	}

	const query = `
		SELECT ` + paymentSelectCols + `
		FROM billing.payments
		WHERE id = $1
		LIMIT 1`

	out, err := scanPaymentRow(db.QueryRowContext(ctx, query, paymentID))
	if err != nil {
		if numan_error.Is(err, sql.ErrNoRows) {
			return nil, numan_error.NewNotFound(numan_error.CodeNotFound, "Billing payment not found.", err)
		}
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Failed to fetch billing payment by ID.",
			err,
		)
	}
	return &out, nil
}

// FuncReserveRecurringPaymentTx atomically reserves an off-session recurring charge attempt using
// a deterministic idempotency_key BEFORE calling serverless/payment (Reserve-Before-Call pattern).
// Returns (record, true, nil) when a new reservation was created, or (existing, false, nil) if already reserved.
func FuncReserveRecurringPaymentTx(ctx context.Context, tx *sql.Tx, rec billing_models.PaymentRecord) (billing_models.PaymentRecord, bool, error) {
	if tx == nil {
		return billing_models.PaymentRecord{}, false, billingNilTxErr()
	}
	idem := strings.TrimSpace(rec.IdempotencyKey)
	if idem == "" {
		return billing_models.PaymentRecord{}, false, numan_error.NewBadRequest(numan_error.CodeBillingMissingIdempotency, "Idempotency key is required for recurring payment reservation.", nil)
	}
	placeholderRef := "pending:" + idem
	if strings.TrimSpace(rec.ExternalPaymentRef) != "" {
		placeholderRef = strings.TrimSpace(rec.ExternalPaymentRef)
	}
	const insertQuery = `
		INSERT INTO billing.payments (
			user_id, subscription_id, checkout_id, provider, external_payment_ref, idempotency_key,
			status, currency, net_amount_minor, vat_amount_minor, gross_amount_minor,
			vat_rate_bps, fx_rate_micros, eur_net_amount_minor, tax_country_code,
			bank_country_code, iban_hash, failure_reason, failure_recoverable,
			settled_at_ms, created_at_ms, updated_at_ms
		) VALUES (
			$1, $2, $3, lower(trim($4)), $5, $6,
			'initiated', upper(trim($7)), $8, $9, $10,
			$11, $12, $13, upper(trim($14)),
			upper(trim($15)), trim($16), '', false,
			0, util.now_ms(), util.now_ms()
		)
		ON CONFLICT (idempotency_key) WHERE idempotency_key <> '' DO NOTHING
		RETURNING ` + paymentSelectCols

	out, err := scanPaymentRow(tx.QueryRowContext(
		ctx,
		insertQuery,
		toSQLNullInt64(rec.UserID),
		toSQLNullInt64(rec.SubscriptionID),
		toSQLNullInt64(rec.CheckoutID),
		rec.Provider,
		placeholderRef,
		idem,
		rec.Currency,
		rec.NetAmountMinor,
		rec.VATAmountMinor,
		rec.GrossAmountMinor,
		rec.VATRateBps,
		rec.FXRateMicros,
		rec.EURNetAmountMinor,
		rec.TaxCountryCode,
		rec.BankCountryCode,
		rec.IBANHash,
	))
	if err == nil {
		return out, true, nil
	}
	if !numan_error.Is(err, sql.ErrNoRows) {
		return billing_models.PaymentRecord{}, false, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Failed to reserve recurring billing payment.",
			err,
		)
	}
	// Already reserved: fetch existing row.
	const fetchQuery = `SELECT ` + paymentSelectCols + ` FROM billing.payments WHERE idempotency_key = $1 LIMIT 1`
	existing, fetchErr := scanPaymentRow(tx.QueryRowContext(ctx, fetchQuery, idem))
	if fetchErr != nil {
		return billing_models.PaymentRecord{}, false, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Failed to fetch existing recurring payment reservation.",
			fetchErr,
		)
	}
	return existing, false, nil
}

// FuncFinalizeRecurringPaymentTx updates a reserved recurring payment with its authoritative PSP external_payment_ref and status.
func FuncFinalizeRecurringPaymentTx(ctx context.Context, tx *sql.Tx, paymentID int64, externalPaymentRef, status, failureReason string, failureRecoverable bool) (billing_models.PaymentRecord, error) {
	if tx == nil {
		return billing_models.PaymentRecord{}, billingNilTxErr()
	}
	const query = `
		UPDATE billing.payments
		SET external_payment_ref = CASE WHEN trim($2) <> '' THEN trim($2) ELSE external_payment_ref END,
		    status = CASE WHEN status IN ('initiated', 'pending_settlement') THEN trim($3) ELSE status END,
		    failure_reason = CASE WHEN trim($4) <> '' THEN trim($4) ELSE failure_reason END,
		    failure_recoverable = $5,
		    updated_at_ms = util.now_ms()
		WHERE id = $1
		RETURNING ` + paymentSelectCols

	out, err := scanPaymentRow(tx.QueryRowContext(ctx, query, paymentID, externalPaymentRef, status, failureReason, failureRecoverable))
	if err != nil {
		return billing_models.PaymentRecord{}, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Failed to finalize recurring billing payment.",
			err,
		)
	}
	return out, nil
}

// FuncListUserPaymentsPG returns a user's paginated payment history enriched with downloadable invoice and credit-note handles.
func FuncListUserPaymentsPG(ctx context.Context, userID int64, limit, offset int) ([]billing_models.UserPaymentHistoryItem, error) {
	if userID <= 0 {
		return nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Valid user_id is required.", nil)
	}
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	if offset < 0 {
		offset = 0
	}
	db := infradb.WriteDB()
	if db == nil {
		return nil, billingNilDBErr("write")
	}

	const query = `
		SELECT
			p.id, p.subscription_id, p.provider, p.status, p.currency,
			p.net_amount_minor, p.vat_amount_minor, p.gross_amount_minor, p.vat_rate_bps,
			p.failure_reason, p.settled_at_ms, p.created_at_ms,
			i.id, COALESCE(i.invoice_number, ''), COALESCE(i.archive_status, ''), COALESCE(i.pdf_storage_key, '')
		FROM billing.payments p
		LEFT JOIN billing.invoices i ON i.payment_id = p.id
		WHERE p.user_id = $1
		ORDER BY p.created_at_ms DESC, p.id DESC
		LIMIT $2 OFFSET $3`

	rows, err := db.QueryContext(ctx, query, userID, limit, offset)
	if err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Failed to list user payment history.",
			err,
		)
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil {
			numan_log.Warn(ctx).Err(closeErr).Dep(numan_log.DepPostgres).Msg("billing_user_payments_rows_close_failed")
		}
	}()

	items := make([]billing_models.UserPaymentHistoryItem, 0)
	paymentIDs := make([]int64, 0)
	indexByPayID := make(map[int64]int)
	for rows.Next() {
		var (
			item          billing_models.UserPaymentHistoryItem
			subID         sql.NullInt64
			invID         sql.NullInt64
			pdfStorageKey string
		)
		if scanErr := rows.Scan(
			&item.PaymentID,
			&subID,
			&item.Provider,
			&item.Status,
			&item.Currency,
			&item.NetAmountMinor,
			&item.VATAmountMinor,
			&item.GrossAmountMinor,
			&item.VATRateBps,
			&item.FailureReason,
			&item.SettledAtMs,
			&item.CreatedAtMs,
			&invID,
			&item.InvoiceNumber,
			&item.InvoiceArchiveStatus,
			&pdfStorageKey,
		); scanErr != nil {
			return nil, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Failed to scan user payment history row.",
				scanErr,
			)
		}
		item.SubscriptionID = nullableInt64Ptr(subID)
		item.InvoiceID = nullableInt64Ptr(invID)
		item.InvoiceDownloadable = item.InvoiceID != nil && strings.TrimSpace(pdfStorageKey) != "" && item.InvoiceArchiveStatus == billing_models.ArchiveStatusArchived
		indexByPayID[item.PaymentID] = len(items)
		paymentIDs = append(paymentIDs, item.PaymentID)
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Failed while iterating user payment history.",
			err,
		)
	}
	if len(paymentIDs) == 0 {
		return items, nil
	}

	const cnQuery = `
		SELECT id, payment_id, credit_note_number, gross_amount_minor, archive_status, pdf_storage_key, issued_at_ms
		FROM billing.credit_notes
		WHERE payment_id = ANY($1)
		  AND user_id = $2
		ORDER BY issued_at_ms DESC, id DESC`

	cnRows, errCN := db.QueryContext(ctx, cnQuery, pq.Array(paymentIDs), userID)
	if errCN != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Failed to load credit notes for user payment history.",
			errCN,
		)
	}
	defer func() {
		if closeErr := cnRows.Close(); closeErr != nil {
			numan_log.Warn(ctx).Err(closeErr).Dep(numan_log.DepPostgres).Msg("billing_user_payment_credit_notes_rows_close_failed")
		}
	}()

	for cnRows.Next() {
		var (
			cn     billing_models.PaymentCreditNoteSummary
			payID  sql.NullInt64
			pdfKey string
		)
		if scanErr := cnRows.Scan(
			&cn.CreditNoteID,
			&payID,
			&cn.CreditNoteNumber,
			&cn.GrossAmountMinor,
			&cn.ArchiveStatus,
			&pdfKey,
			&cn.IssuedAtMs,
		); scanErr != nil {
			return nil, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Failed to scan payment credit note summary.",
				scanErr,
			)
		}
		if !payID.Valid {
			continue
		}
		cn.Downloadable = strings.TrimSpace(pdfKey) != "" && cn.ArchiveStatus == billing_models.ArchiveStatusArchived
		if idx, ok := indexByPayID[payID.Int64]; ok {
			items[idx].CreditNotes = append(items[idx].CreditNotes, cn)
		}
	}
	if err := cnRows.Err(); err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Failed while iterating payment credit notes.",
			err,
		)
	}
	return items, nil
}

// FuncHasUserChargebackHistoryPG returns true if userID has any prior SEPA/card chargeback,
// chargeback-revoked subscription, or active IBAN blacklist entry linked to their account.
func FuncHasUserChargebackHistoryPG(ctx context.Context, userID int64) (bool, error) {
	if userID <= 0 {
		return false, nil
	}
	db := infradb.WriteDB()
	if db == nil {
		return false, billingNilDBErr("write")
	}

	const query = `
		SELECT (
			EXISTS (SELECT 1 FROM billing.payments WHERE user_id = $1 AND status = 'chargeback')
			OR EXISTS (SELECT 1 FROM billing.subscriptions WHERE user_id = $1 AND status = 'revoked_chargeback')
			OR EXISTS (SELECT 1 FROM billing.iban_blacklist WHERE source_user_id = $1)
		)`

	var hasHistory bool
	if err := db.QueryRowContext(ctx, query, userID).Scan(&hasHistory); err != nil {
		return false, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Failed to check user chargeback history.",
			err,
		)
	}
	return hasHistory, nil
}
