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

const checkoutSelectCols = `
	id, user_id, idempotency_key, provider, mode, plan_code, price_id::text, price_snapshot_json::text, status, currency,
	net_amount_minor, vat_amount_minor, gross_amount_minor, vat_rate_bps,
	tax_country_code, oss_applied, fx_rate_micros, external_session_id,
	external_ref_id, redirect_url, disable_auto_renew, consent_id, expires_at_ms, created_at_ms, updated_at_ms`

func scanCheckoutRow(scanner interface{ Scan(dest ...any) error }) (billing_models.CheckoutRecord, error) {
	var (
		rec       billing_models.CheckoutRecord
		uid       sql.NullInt64
		priceID   sql.NullString
		consentID sql.NullInt64
	)
	err := scanner.Scan(
		&rec.ID,
		&uid,
		&rec.IdempotencyKey,
		&rec.Provider,
		&rec.Mode,
		&rec.PlanCode,
		&priceID,
		&rec.PriceSnapshotJSON,
		&rec.Status,
		&rec.Currency,
		&rec.NetAmountMinor,
		&rec.VATAmountMinor,
		&rec.GrossAmountMinor,
		&rec.VATRateBps,
		&rec.TaxCountryCode,
		&rec.OSSApplied,
		&rec.FXRateMicros,
		&rec.ExternalSessionID,
		&rec.ExternalRefID,
		&rec.RedirectURL,
		&rec.DisableAutoRenew,
		&consentID,
		&rec.ExpiresAtMs,
		&rec.CreatedAtMs,
		&rec.UpdatedAtMs,
	)
	if err != nil {
		return billing_models.CheckoutRecord{}, err
	}
	rec.UserID = nullableInt64Ptr(uid)
	rec.PriceID = nullableStringPtr(priceID)
	rec.ConsentID = nullableInt64Ptr(consentID)
	return rec, nil
}

// FuncInsertCheckoutTx inserts a new checkout record inside an ACID transaction.
// When rec.ID > 0, the caller-supplied checkout ID is persisted explicitly so billing.checkouts.id
// matches the CheckoutID transmitted to serverless/payment.
func FuncInsertCheckoutTx(ctx context.Context, tx *sql.Tx, rec billing_models.CheckoutRecord) (billing_models.CheckoutRecord, error) {
	if tx == nil {
		return billing_models.CheckoutRecord{}, billingNilTxErr()
	}

	var row *sql.Row
	if rec.ID > 0 {
		const queryWithID = `
			INSERT INTO billing.checkouts (
				id, user_id, idempotency_key, provider, mode, plan_code, price_id, price_snapshot_json, status, currency,
				net_amount_minor, vat_amount_minor, gross_amount_minor, vat_rate_bps,
				tax_country_code, oss_applied, fx_rate_micros, external_session_id,
				external_ref_id, redirect_url, disable_auto_renew, consent_id, expires_at_ms, created_at_ms, updated_at_ms
			) VALUES (
				$1, $2, $3, $4, $5, $6, $7::uuid, $8::jsonb, $9, $10,
				$11, $12, $13, $14,
				$15, $16, $17, $18,
				$19, $20, $21, $22, $23, util.now_ms(), util.now_ms()
			)
			RETURNING ` + checkoutSelectCols

		row = tx.QueryRowContext(
			ctx,
			queryWithID,
			rec.ID,
			toSQLNullInt64(rec.UserID),
			strings.TrimSpace(rec.IdempotencyKey),
			strings.ToLower(strings.TrimSpace(rec.Provider)),
			strings.TrimSpace(rec.Mode),
			strings.TrimSpace(rec.PlanCode),
			toSQLNullStringPtr(rec.PriceID),
			normalizeJSONBObject(rec.PriceSnapshotJSON),
			strings.TrimSpace(rec.Status),
			strings.ToUpper(strings.TrimSpace(rec.Currency)),
			rec.NetAmountMinor,
			rec.VATAmountMinor,
			rec.GrossAmountMinor,
			rec.VATRateBps,
			strings.ToUpper(strings.TrimSpace(rec.TaxCountryCode)),
			rec.OSSApplied,
			rec.FXRateMicros,
			rec.ExternalSessionID,
			rec.ExternalRefID,
			rec.RedirectURL,
			rec.DisableAutoRenew,
			toSQLNullInt64(rec.ConsentID),
			rec.ExpiresAtMs,
		)
	} else {
		const query = `
			INSERT INTO billing.checkouts (
				user_id, idempotency_key, provider, mode, plan_code, price_id, price_snapshot_json, status, currency,
				net_amount_minor, vat_amount_minor, gross_amount_minor, vat_rate_bps,
				tax_country_code, oss_applied, fx_rate_micros, external_session_id,
				external_ref_id, redirect_url, disable_auto_renew, consent_id, expires_at_ms, created_at_ms, updated_at_ms
			) VALUES (
				$1, $2, $3, $4, $5, $6::uuid, $7::jsonb, $8, $9,
				$10, $11, $12, $13,
				$14, $15, $16, $17,
				$18, $19, $20, $21, $22, util.now_ms(), util.now_ms()
			)
			RETURNING ` + checkoutSelectCols

		row = tx.QueryRowContext(
			ctx,
			query,
			toSQLNullInt64(rec.UserID),
			strings.TrimSpace(rec.IdempotencyKey),
			strings.ToLower(strings.TrimSpace(rec.Provider)),
			strings.TrimSpace(rec.Mode),
			strings.TrimSpace(rec.PlanCode),
			toSQLNullStringPtr(rec.PriceID),
			normalizeJSONBObject(rec.PriceSnapshotJSON),
			strings.TrimSpace(rec.Status),
			strings.ToUpper(strings.TrimSpace(rec.Currency)),
			rec.NetAmountMinor,
			rec.VATAmountMinor,
			rec.GrossAmountMinor,
			rec.VATRateBps,
			strings.ToUpper(strings.TrimSpace(rec.TaxCountryCode)),
			rec.OSSApplied,
			rec.FXRateMicros,
			rec.ExternalSessionID,
			rec.ExternalRefID,
			rec.RedirectURL,
			rec.DisableAutoRenew,
			toSQLNullInt64(rec.ConsentID),
			rec.ExpiresAtMs,
		)
	}
	out, err := scanCheckoutRow(row)
	if err != nil {
		return billing_models.CheckoutRecord{}, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Failed to insert billing checkout.",
			err,
		)
	}
	return out, nil
}

// FuncGetCheckoutByIdempotencyPG fetches an existing checkout by (userID, idempotencyKey).
func FuncGetCheckoutByIdempotencyPG(ctx context.Context, userID int64, idempotencyKey string) (*billing_models.CheckoutRecord, error) {
	if userID <= 0 || strings.TrimSpace(idempotencyKey) == "" {
		return nil, numan_error.NewBadRequest(numan_error.CodeBillingMissingIdempotency, "Valid user_id and idempotency_key are required.", nil)
	}
	db := infradb.WriteDB()
	if db == nil {
		return nil, billingNilDBErr("write")
	}

	const query = `
		SELECT ` + checkoutSelectCols + `
		FROM billing.checkouts
		WHERE user_id = $1
		  AND idempotency_key = $2
		LIMIT 1`

	out, err := scanCheckoutRow(db.QueryRowContext(ctx, query, userID, strings.TrimSpace(idempotencyKey)))
	if err != nil {
		if numan_error.Is(err, sql.ErrNoRows) {
			return nil, numan_error.NewNotFound(numan_error.CodeNotFound, "Checkout not found.", err)
		}
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Failed to lookup checkout by idempotency key.",
			err,
		)
	}
	return &out, nil
}

// FuncGetCheckoutByExternalRefTx fetches a checkout by (provider, externalRefID) inside an ACID transaction.
func FuncGetCheckoutByExternalRefTx(ctx context.Context, tx *sql.Tx, provider, externalRefID string) (*billing_models.CheckoutRecord, error) {
	if tx == nil {
		return nil, billingNilTxErr()
	}
	trimmedRef := strings.TrimSpace(externalRefID)
	if trimmedRef == "" {
		return nil, numan_error.NewNotFound(numan_error.CodeNotFound, "Checkout not found for external reference.", nil)
	}
	const query = `
		SELECT ` + checkoutSelectCols + `
		FROM billing.checkouts
		WHERE id = (
			SELECT id FROM (
				SELECT id FROM billing.checkouts
				WHERE provider = lower(trim($1)) AND external_ref_id <> '' AND external_ref_id = $2
				UNION ALL
				SELECT id FROM billing.checkouts
				WHERE provider = lower(trim($1)) AND external_session_id <> '' AND external_session_id = $2
			) matched
			ORDER BY id DESC
			LIMIT 1
		)
		FOR UPDATE`

	out, err := scanCheckoutRow(tx.QueryRowContext(ctx, query, provider, trimmedRef))
	if err != nil {
		if numan_error.Is(err, sql.ErrNoRows) {
			return nil, numan_error.NewNotFound(numan_error.CodeNotFound, "Checkout not found for external reference.", err)
		}
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Failed to lookup checkout by external reference.",
			err,
		)
	}
	return &out, nil
}

// FuncUpdateCheckoutExternalTx updates provider session metadata and status on an existing checkout inside tx.
func FuncUpdateCheckoutExternalTx(
	ctx context.Context,
	tx *sql.Tx,
	checkoutID int64,
	provider string,
	status string,
	externalSessionID string,
	externalRefID string,
	redirectURL string,
	expiresAtMs int64,
	consentID *int64,
) error {
	if tx == nil {
		return billingNilTxErr()
	}
	const query = `
		UPDATE billing.checkouts
		SET provider = COALESCE(NULLIF(lower(trim($2)), ''), provider),
		    status = $3,
		    external_session_id = COALESCE(NULLIF($4, ''), external_session_id),
		    external_ref_id = COALESCE(NULLIF($5, ''), external_ref_id),
		    redirect_url = COALESCE(NULLIF($6, ''), redirect_url),
		    expires_at_ms = CASE WHEN $7 > 0 THEN $7 ELSE expires_at_ms END,
		    consent_id = COALESCE($8, consent_id),
		    updated_at_ms = util.now_ms()
		WHERE id = $1`
	if _, err := tx.ExecContext(
		ctx,
		query,
		checkoutID,
		strings.TrimSpace(provider),
		strings.TrimSpace(status),
		strings.TrimSpace(externalSessionID),
		strings.TrimSpace(externalRefID),
		strings.TrimSpace(redirectURL),
		expiresAtMs,
		toSQLNullInt64(consentID),
	); err != nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Failed to update checkout external session metadata.",
			err,
		)
	}
	return nil
}

// FuncInsertConsentTx persists an immutable consumer consent and withdrawal-waiver record inside tx.
func FuncInsertConsentTx(ctx context.Context, tx *sql.Tx, rec billing_models.ConsumerConsentRecord) (billing_models.ConsumerConsentRecord, error) {
	if tx == nil {
		return billing_models.ConsumerConsentRecord{}, billingNilTxErr()
	}
	const query = `
		INSERT INTO billing.consumer_consents (
			user_id, checkout_id, terms_version, terms_accepted, auto_renewal_accepted,
			withdrawal_waiver_accepted, waiver_text_hash, ip_hash, ua_hash,
			consented_at_ms, durable_medium_sent_at_ms, retention_until_ms, created_at_ms
		) VALUES (
			$1, $2, $3, $4, $5,
			$6, $7, $8, $9,
			$10, $11, $12, util.now_ms()
		)
		RETURNING id, user_id, checkout_id, terms_version, terms_accepted, auto_renewal_accepted,
			withdrawal_waiver_accepted, waiver_text_hash, ip_hash, ua_hash,
			consented_at_ms, durable_medium_sent_at_ms, retention_until_ms, created_at_ms`

	var (
		out billing_models.ConsumerConsentRecord
		uid sql.NullInt64
	)
	row := tx.QueryRowContext(
		ctx,
		query,
		toSQLNullInt64(rec.UserID),
		rec.CheckoutID,
		strings.TrimSpace(rec.TermsVersion),
		rec.TermsAccepted,
		rec.AutoRenewalAccepted,
		rec.WithdrawalWaiverAccepted,
		strings.TrimSpace(rec.WaiverTextHash),
		strings.TrimSpace(rec.IPHash),
		strings.TrimSpace(rec.UAHash),
		rec.ConsentedAtMs,
		rec.DurableMediumSentAtMs,
		rec.RetentionUntilMs,
	)
	if err := row.Scan(
		&out.ID,
		&uid,
		&out.CheckoutID,
		&out.TermsVersion,
		&out.TermsAccepted,
		&out.AutoRenewalAccepted,
		&out.WithdrawalWaiverAccepted,
		&out.WaiverTextHash,
		&out.IPHash,
		&out.UAHash,
		&out.ConsentedAtMs,
		&out.DurableMediumSentAtMs,
		&out.RetentionUntilMs,
		&out.CreatedAtMs,
	); err != nil {
		return billing_models.ConsumerConsentRecord{}, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Failed to insert consumer consent proof.",
			err,
		)
	}
	out.UserID = nullableInt64Ptr(uid)
	return out, nil
}

// FuncMarkConsentDurableMediumSentPG records the timestamp when durable-medium confirmation email was dispatched.
func FuncMarkConsentDurableMediumSentPG(ctx context.Context, consentID int64, sentAtMs int64) error {
	if consentID <= 0 || sentAtMs <= 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Valid consent_id and sent_at_ms are required.", nil)
	}
	db := infradb.WriteDB()
	if db == nil {
		return billingNilDBErr("write")
	}

	const query = `
		UPDATE billing.consumer_consents
		SET durable_medium_sent_at_ms = CASE
			WHEN durable_medium_sent_at_ms = 0 THEN $2
			ELSE durable_medium_sent_at_ms
		END
		WHERE id = $1`
	if _, err := db.ExecContext(ctx, query, consentID, sentAtMs); err != nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Failed to update consumer consent durable medium timestamp.",
			err,
		)
	}
	return nil
}

// FuncInsertVATProofTx persists an EU VAT 2-proof country evidence record (10-year retention) inside tx.
func FuncInsertVATProofTx(ctx context.Context, tx *sql.Tx, rec billing_models.VATCountryProofRecord) (billing_models.VATCountryProofRecord, error) {
	if tx == nil {
		return billing_models.VATCountryProofRecord{}, billingNilTxErr()
	}
	const query = `
		INSERT INTO billing.vat_country_proofs (
			user_id, checkout_id, payment_id, ip_country_code, bank_country_code,
			third_proof_type, third_proof_country_code, resolved_country_code,
			decision_policy, evidence_hash, retention_until_ms, created_at_ms
		) VALUES (
			$1, $2, $3, $4, $5,
			$6, $7, $8,
			$9, $10, $11, util.now_ms()
		)
		RETURNING id, user_id, checkout_id, payment_id, ip_country_code, bank_country_code,
			third_proof_type, third_proof_country_code, resolved_country_code,
			decision_policy, evidence_hash, retention_until_ms, created_at_ms`

	var (
		out        billing_models.VATCountryProofRecord
		uid        sql.NullInt64
		checkoutID sql.NullInt64
		paymentID  sql.NullInt64
	)
	row := tx.QueryRowContext(
		ctx,
		query,
		toSQLNullInt64(rec.UserID),
		toSQLNullInt64(rec.CheckoutID),
		toSQLNullInt64(rec.PaymentID),
		strings.ToUpper(strings.TrimSpace(rec.IPCountryCode)),
		strings.ToUpper(strings.TrimSpace(rec.BankCountryCode)),
		strings.TrimSpace(rec.ThirdProofType),
		strings.ToUpper(strings.TrimSpace(rec.ThirdProofCountryCode)),
		strings.ToUpper(strings.TrimSpace(rec.ResolvedCountryCode)),
		strings.TrimSpace(rec.DecisionPolicy),
		strings.TrimSpace(rec.EvidenceHash),
		rec.RetentionUntilMs,
	)
	if err := row.Scan(
		&out.ID,
		&uid,
		&checkoutID,
		&paymentID,
		&out.IPCountryCode,
		&out.BankCountryCode,
		&out.ThirdProofType,
		&out.ThirdProofCountryCode,
		&out.ResolvedCountryCode,
		&out.DecisionPolicy,
		&out.EvidenceHash,
		&out.RetentionUntilMs,
		&out.CreatedAtMs,
	); err != nil {
		return billing_models.VATCountryProofRecord{}, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Failed to insert VAT country proof record.",
			err,
		)
	}
	out.UserID = nullableInt64Ptr(uid)
	out.CheckoutID = nullableInt64Ptr(checkoutID)
	out.PaymentID = nullableInt64Ptr(paymentID)
	return out, nil
}
