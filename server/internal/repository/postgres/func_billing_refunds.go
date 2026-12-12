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

const refundSelectCols = `
	id, payment_id, idempotency_key, provider, external_refund_ref,
	authorized_by_user_id, requested_full, request_hash,
	amount_minor, currency, reason, status, created_at_ms, updated_at_ms`

func scanRefundRow(scanner interface{ Scan(dest ...any) error }) (billing_models.RefundRecord, error) {
	var rec billing_models.RefundRecord
	err := scanner.Scan(
		&rec.ID,
		&rec.PaymentID,
		&rec.IdempotencyKey,
		&rec.Provider,
		&rec.ExternalRefundRef,
		&rec.AuthorizedByUserID,
		&rec.RequestedFull,
		&rec.RequestHash,
		&rec.AmountMinor,
		&rec.Currency,
		&rec.Reason,
		&rec.Status,
		&rec.CreatedAtMs,
		&rec.UpdatedAtMs,
	)
	if err != nil {
		return billing_models.RefundRecord{}, err
	}
	return rec, nil
}

// FuncGetPaymentByIDForUpdateTx fetches and row-locks a payment by primary ID inside an ACID transaction.
// Required for transactional cumulative partial refund balance enforcement (M3).
func FuncGetPaymentByIDForUpdateTx(ctx context.Context, tx *sql.Tx, paymentID int64) (*billing_models.PaymentRecord, error) {
	if tx == nil {
		return nil, billingNilTxErr()
	}
	if paymentID <= 0 {
		return nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Valid payment_id is required.", nil)
	}
	const query = `
		SELECT ` + paymentSelectCols + `
		FROM billing.payments
		WHERE id = $1
		LIMIT 1
		FOR UPDATE`

	out, err := scanPaymentRow(tx.QueryRowContext(ctx, query, paymentID))
	if err != nil {
		if numan_error.Is(err, sql.ErrNoRows) {
			return nil, numan_error.NewNotFound(numan_error.CodeNotFound, "Billing payment not found.", err)
		}
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Failed to lock billing payment for update.",
			err,
		)
	}
	return &out, nil
}

// FuncGetRefundByIdempotencyTx fetches and row-locks an existing refund by idempotency_key inside tx.
func FuncGetRefundByIdempotencyTx(ctx context.Context, tx *sql.Tx, idempotencyKey string) (*billing_models.RefundRecord, error) {
	if tx == nil {
		return nil, billingNilTxErr()
	}
	trimmed := strings.TrimSpace(idempotencyKey)
	if trimmed == "" {
		return nil, numan_error.NewBadRequest(numan_error.CodeBillingMissingIdempotency, "Refund idempotency_key is required.", nil)
	}
	const query = `
		SELECT ` + refundSelectCols + `
		FROM billing.refunds
		WHERE idempotency_key = $1
		LIMIT 1
		FOR UPDATE`

	out, err := scanRefundRow(tx.QueryRowContext(ctx, query, trimmed))
	if err != nil {
		if numan_error.Is(err, sql.ErrNoRows) {
			return nil, numan_error.NewNotFound(numan_error.CodeNotFound, "Refund record not found.", err)
		}
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Failed to lookup refund by idempotency key.",
			err,
		)
	}
	return &out, nil
}

// FuncSumActiveRefundedAmountTx returns the cumulative amount_minor of all pending, succeeded,
// and ambiguous refunds recorded against paymentID inside the caller's locked ACID transaction.
// Ambiguous reservations MUST remain locked until reconciled against the PSP.
func FuncSumActiveRefundedAmountTx(ctx context.Context, tx *sql.Tx, paymentID int64) (int64, error) {
	if tx == nil {
		return 0, billingNilTxErr()
	}
	const query = `
		SELECT COALESCE(SUM(amount_minor), 0)::bigint
		FROM billing.refunds
		WHERE payment_id = $1
		  AND status IN ('pending', 'succeeded', 'ambiguous')`

	var total int64
	if err := tx.QueryRowContext(ctx, query, paymentID).Scan(&total); err != nil {
		return 0, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Failed to sum refunded balance for payment.",
			err,
		)
	}
	return total, nil
}

// FuncSumSucceededRefundedAmountTx returns the cumulative amount_minor of confirmed succeeded
// refunds recorded against paymentID inside the caller's locked ACID transaction.
func FuncSumSucceededRefundedAmountTx(ctx context.Context, tx *sql.Tx, paymentID int64) (int64, error) {
	if tx == nil {
		return 0, billingNilTxErr()
	}
	const query = `
		SELECT COALESCE(SUM(amount_minor), 0)::bigint
		FROM billing.refunds
		WHERE payment_id = $1
		  AND status = 'succeeded'`

	var total int64
	if err := tx.QueryRowContext(ctx, query, paymentID).Scan(&total); err != nil {
		return 0, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Failed to sum succeeded refund balance for payment.",
			err,
		)
	}
	return total, nil
}

// FuncInsertRefundTx durably inserts a new refund reservation row inside tx.
func FuncInsertRefundTx(ctx context.Context, tx *sql.Tx, rec billing_models.RefundRecord) (billing_models.RefundRecord, error) {
	if tx == nil {
		return billing_models.RefundRecord{}, billingNilTxErr()
	}
	status := strings.TrimSpace(rec.Status)
	if status == "" {
		status = billing_models.RefundStatusPending
	}
	const query = `
		INSERT INTO billing.refunds (
			payment_id, idempotency_key, provider, external_refund_ref,
			authorized_by_user_id, requested_full, request_hash,
			amount_minor, currency, reason, status, created_at_ms, updated_at_ms
		) VALUES (
			$1, trim($2), lower(trim($3)), trim($4),
			$5, $6, trim($7),
			$8, upper(trim($9)), trim($10), $11, util.now_ms(), util.now_ms()
		)
		RETURNING ` + refundSelectCols

	row := tx.QueryRowContext(
		ctx,
		query,
		rec.PaymentID,
		rec.IdempotencyKey,
		rec.Provider,
		rec.ExternalRefundRef,
		rec.AuthorizedByUserID,
		rec.RequestedFull,
		rec.RequestHash,
		rec.AmountMinor,
		rec.Currency,
		rec.Reason,
		status,
	)
	out, err := scanRefundRow(row)
	if err != nil {
		return billing_models.RefundRecord{}, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Failed to insert billing refund reservation.",
			err,
		)
	}
	return out, nil
}

// FuncGetRefundByExternalRefTx fetches and row-locks a refund by (provider, external_refund_ref) inside tx.
func FuncGetRefundByExternalRefTx(ctx context.Context, tx *sql.Tx, provider, externalRefundRef string) (*billing_models.RefundRecord, error) {
	if tx == nil {
		return nil, billingNilTxErr()
	}
	ref := strings.TrimSpace(externalRefundRef)
	if ref == "" {
		return nil, numan_error.NewNotFound(numan_error.CodeNotFound, "Refund record not found.", nil)
	}
	const query = `
		SELECT ` + refundSelectCols + `
		FROM billing.refunds
		WHERE provider = lower(trim($1))
		  AND external_refund_ref <> ''
		  AND external_refund_ref = $2
		LIMIT 1
		FOR UPDATE`

	out, err := scanRefundRow(tx.QueryRowContext(ctx, query, provider, ref))
	if err != nil {
		if numan_error.Is(err, sql.ErrNoRows) {
			return nil, numan_error.NewNotFound(numan_error.CodeNotFound, "Refund record not found.", err)
		}
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Failed to lookup refund by external reference.",
			err,
		)
	}
	return &out, nil
}

// FuncUpdateRefundStatusTx finalizes a pending/ambiguous refund row inside the caller's ACID transaction.
// Monotonic terminal guard prevents late timeouts/errors from overwriting an already-succeeded or failed refund.
func FuncUpdateRefundStatusTx(ctx context.Context, tx *sql.Tx, refundID int64, status, externalRefundRef string) (billing_models.RefundRecord, error) {
	if tx == nil {
		return billing_models.RefundRecord{}, billingNilTxErr()
	}
	if refundID <= 0 {
		return billing_models.RefundRecord{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Valid refund_id is required.", nil)
	}
	const query = `
		UPDATE billing.refunds
		SET status = $2,
		    external_refund_ref = COALESCE(NULLIF(trim($3), ''), external_refund_ref),
		    updated_at_ms = util.now_ms()
		WHERE id = $1
		  AND status IN ('pending', 'ambiguous')
		RETURNING ` + refundSelectCols

	out, err := scanRefundRow(tx.QueryRowContext(ctx, query, refundID, strings.TrimSpace(status), externalRefundRef))
	if err != nil {
		if numan_error.Is(err, sql.ErrNoRows) {
			return billing_models.RefundRecord{}, numan_error.NewConflict(numan_error.CodeBillingInvalidTransition, "Refund record is missing or already in a terminal state.", err)
		}
		return billing_models.RefundRecord{}, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Failed to update billing refund status.",
			err,
		)
	}
	return out, nil
}

// FuncUpdateRefundStatusPG finalizes a pending or ambiguous refund row to succeeded, failed, or ambiguous.
// Monotonic terminal guard prevents late timeouts/errors from regressing an already-finalized refund.
func FuncUpdateRefundStatusPG(ctx context.Context, refundID int64, status, externalRefundRef string) (billing_models.RefundRecord, error) {
	if refundID <= 0 {
		return billing_models.RefundRecord{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Valid refund_id is required.", nil)
	}
	db := infradb.WriteDB()
	if db == nil {
		return billing_models.RefundRecord{}, billingNilDBErr("write")
	}
	const query = `
		UPDATE billing.refunds
		SET status = $2,
		    external_refund_ref = COALESCE(NULLIF(trim($3), ''), external_refund_ref),
		    updated_at_ms = util.now_ms()
		WHERE id = $1
		  AND status IN ('pending', 'ambiguous')
		RETURNING ` + refundSelectCols

	out, err := scanRefundRow(db.QueryRowContext(ctx, query, refundID, strings.TrimSpace(status), externalRefundRef))
	if err != nil {
		if numan_error.Is(err, sql.ErrNoRows) {
			return billing_models.RefundRecord{}, numan_error.NewConflict(numan_error.CodeBillingInvalidTransition, "Refund record is missing or already in a terminal state.", err)
		}
		return billing_models.RefundRecord{}, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Failed to update billing refund status.",
			err,
		)
	}
	return out, nil
}

// FuncListPendingOrAmbiguousRefundsPG lists pending/ambiguous refund reservations older than olderThanMs
// for safe read-only reconciliation polling against the PSP.
func FuncListPendingOrAmbiguousRefundsPG(ctx context.Context, olderThanMs int64, limit int) ([]billing_models.RefundRecord, error) {
	if limit <= 0 || limit > 500 {
		limit = 50
	}
	db := infradb.WriteDB()
	if db == nil {
		return nil, billingNilDBErr("write")
	}
	const query = `
		SELECT ` + refundSelectCols + `
		FROM billing.refunds
		WHERE status IN ('pending', 'ambiguous')
		  AND updated_at_ms <= $1
		ORDER BY updated_at_ms ASC, id ASC
		LIMIT $2`

	rows, err := db.QueryContext(ctx, query, olderThanMs, limit)
	if err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Failed to list pending or ambiguous billing refunds.",
			err,
		)
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil {
			numan_log.Warn(ctx).Err(closeErr).Dep(numan_log.DepPostgres).Msg("billing_pending_refunds_rows_close_failed")
		}
	}()

	results := make([]billing_models.RefundRecord, 0)
	for rows.Next() {
		rec, scanErr := scanRefundRow(rows)
		if scanErr != nil {
			return nil, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Failed to scan pending or ambiguous billing refund.",
				scanErr,
			)
		}
		results = append(results, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Failed while iterating pending or ambiguous billing refunds.",
			err,
		)
	}
	return results, nil
}
