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

const mandateSelectCols = `
	id, user_id, provider, external_mandate_ref, external_customer_ref, mandate_rum, status,
	iban_hash, bank_country_code, signed_at_ms, cancelled_at_ms,
	evidence_json::text, created_at_ms, updated_at_ms`

func scanMandateRow(scanner interface{ Scan(dest ...any) error }) (billing_models.MandateRecord, error) {
	var (
		rec billing_models.MandateRecord
		uid sql.NullInt64
	)
	err := scanner.Scan(
		&rec.ID,
		&uid,
		&rec.Provider,
		&rec.ExternalMandateRef,
		&rec.ExternalCustomerRef,
		&rec.MandateRUM,
		&rec.Status,
		&rec.IBANHash,
		&rec.BankCountryCode,
		&rec.SignedAtMs,
		&rec.CancelledAtMs,
		&rec.EvidenceJSON,
		&rec.CreatedAtMs,
		&rec.UpdatedAtMs,
	)
	if err != nil {
		return billing_models.MandateRecord{}, err
	}
	rec.UserID = nullableInt64Ptr(uid)
	return rec, nil
}

// FuncUpsertMandateTx atomically inserts or updates a SEPA/BACS mandate record inside tx.
func FuncUpsertMandateTx(ctx context.Context, tx *sql.Tx, rec billing_models.MandateRecord) (billing_models.MandateRecord, error) {
	if tx == nil {
		return billing_models.MandateRecord{}, billingNilTxErr()
	}
	evidence := strings.TrimSpace(rec.EvidenceJSON)
	if evidence == "" {
		evidence = "{}"
	}
	const query = `
		INSERT INTO billing.mandates (
			user_id, provider, external_mandate_ref, external_customer_ref, mandate_rum, status,
			iban_hash, bank_country_code, signed_at_ms, cancelled_at_ms,
			evidence_json, created_at_ms, updated_at_ms
		) VALUES (
			$1, lower(trim($2)), trim($3), trim($4), $5, $6,
			$7, upper(trim($8)), $9, $10,
			$11::jsonb, util.now_ms(), util.now_ms()
		)
		ON CONFLICT (provider, external_mandate_ref) DO UPDATE
		SET user_id = COALESCE(EXCLUDED.user_id, billing.mandates.user_id),
		    external_customer_ref = COALESCE(NULLIF(EXCLUDED.external_customer_ref, ''), billing.mandates.external_customer_ref),
		    mandate_rum = COALESCE(NULLIF(EXCLUDED.mandate_rum, ''), billing.mandates.mandate_rum),
		    status = EXCLUDED.status,
		    iban_hash = COALESCE(NULLIF(EXCLUDED.iban_hash, ''), billing.mandates.iban_hash),
		    bank_country_code = COALESCE(NULLIF(EXCLUDED.bank_country_code, ''), billing.mandates.bank_country_code),
		    signed_at_ms = CASE WHEN EXCLUDED.signed_at_ms > 0 THEN EXCLUDED.signed_at_ms ELSE billing.mandates.signed_at_ms END,
		    cancelled_at_ms = CASE WHEN EXCLUDED.cancelled_at_ms > 0 THEN EXCLUDED.cancelled_at_ms ELSE billing.mandates.cancelled_at_ms END,
		    evidence_json = CASE WHEN EXCLUDED.evidence_json <> '{}'::jsonb THEN EXCLUDED.evidence_json ELSE billing.mandates.evidence_json END,
		    updated_at_ms = util.now_ms()
		RETURNING ` + mandateSelectCols

	row := tx.QueryRowContext(
		ctx,
		query,
		toSQLNullInt64(rec.UserID),
		rec.Provider,
		rec.ExternalMandateRef,
		strings.TrimSpace(rec.ExternalCustomerRef),
		strings.TrimSpace(rec.MandateRUM),
		strings.TrimSpace(rec.Status),
		strings.TrimSpace(rec.IBANHash),
		rec.BankCountryCode,
		rec.SignedAtMs,
		rec.CancelledAtMs,
		evidence,
	)
	out, err := scanMandateRow(row)
	if err != nil {
		return billing_models.MandateRecord{}, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Failed to upsert billing mandate.",
			err,
		)
	}
	return out, nil
}

// FuncGetMandateByExternalRefTx fetches and row-locks a mandate by (provider, externalMandateRef) inside tx.
func FuncGetMandateByExternalRefTx(ctx context.Context, tx *sql.Tx, provider, externalMandateRef string) (*billing_models.MandateRecord, error) {
	if tx == nil {
		return nil, billingNilTxErr()
	}
	const query = `
		SELECT ` + mandateSelectCols + `
		FROM billing.mandates
		WHERE provider = lower(trim($1))
		  AND external_mandate_ref = trim($2)
		LIMIT 1
		FOR UPDATE`

	out, err := scanMandateRow(tx.QueryRowContext(ctx, query, provider, externalMandateRef))
	if err != nil {
		if numan_error.Is(err, sql.ErrNoRows) {
			return nil, numan_error.NewNotFound(numan_error.CodeNotFound, "Billing mandate not found.", err)
		}
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Failed to fetch billing mandate by external reference.",
			err,
		)
	}
	return &out, nil
}

// FuncGetMandateByIDPG fetches a mandate record by ID from the authoritative write primary.
func FuncGetMandateByIDPG(ctx context.Context, mandateID int64) (*billing_models.MandateRecord, error) {
	if mandateID <= 0 {
		return nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Valid mandate_id is required.", nil)
	}
	db := infradb.WriteDB()
	if db == nil {
		return nil, billingNilDBErr("write")
	}

	const query = `
		SELECT ` + mandateSelectCols + `
		FROM billing.mandates
		WHERE id = $1
		LIMIT 1`

	out, err := scanMandateRow(db.QueryRowContext(ctx, query, mandateID))
	if err != nil {
		if numan_error.Is(err, sql.ErrNoRows) {
			return nil, numan_error.NewNotFound(numan_error.CodeNotFound, "Billing mandate not found.", err)
		}
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Failed to fetch billing mandate by ID.",
			err,
		)
	}
	return &out, nil
}

// FuncListUserActiveMandatesPG returns all active or pending mandates owned by userID so
// GDPR erasure can cancel recurring billing at the originating PSPs before anonymization.
func FuncListUserActiveMandatesPG(ctx context.Context, userID int64) ([]billing_models.MandateRecord, error) {
	if userID <= 0 {
		return nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Valid user_id is required.", nil)
	}
	db := infradb.WriteDB()
	if db == nil {
		return nil, billingNilDBErr("write")
	}

	const query = `
		SELECT ` + mandateSelectCols + `
		FROM billing.mandates
		WHERE user_id = $1
		  AND status IN ('active', 'pending')
		  AND external_mandate_ref <> ''
		ORDER BY id ASC`

	rows, err := db.QueryContext(ctx, query, userID)
	if err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Failed to list user active billing mandates.",
			err,
		)
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil {
			numan_log.Warn(ctx).Err(closeErr).Dep(numan_log.DepPostgres).Msg("billing_user_active_mandates_rows_close_failed")
		}
	}()

	results := make([]billing_models.MandateRecord, 0)
	for rows.Next() {
		rec, scanErr := scanMandateRow(rows)
		if scanErr != nil {
			return nil, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Failed to scan user active billing mandate.",
				scanErr,
			)
		}
		results = append(results, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Failed while iterating user active billing mandates.",
			err,
		)
	}
	return results, nil
}
