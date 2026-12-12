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

const subscriptionSelectCols = `
	id, user_id, provider, plan_code, price_id::text, price_snapshot_json::text, tier, mode, status, mandate_id,
	currency, net_amount_minor, vat_amount_minor, gross_amount_minor,
	vat_rate_bps, tax_country_code, oss_applied, current_period_start_ms, current_period_end_ms,
	grace_until_ms, cancel_at_period_end, cancelled_at_ms, next_retry_at_ms,
	retry_count, annual_renewal_notified_at_ms, sepa_prenotified_at_ms,
	version, created_at_ms, updated_at_ms`

func scanSubscriptionRow(scanner interface{ Scan(dest ...any) error }) (billing_models.SubscriptionRecord, error) {
	var (
		rec       billing_models.SubscriptionRecord
		uid       sql.NullInt64
		priceID   sql.NullString
		mandateID sql.NullInt64
	)
	err := scanner.Scan(
		&rec.ID,
		&uid,
		&rec.Provider,
		&rec.PlanCode,
		&priceID,
		&rec.PriceSnapshotJSON,
		&rec.Tier,
		&rec.Mode,
		&rec.Status,
		&mandateID,
		&rec.Currency,
		&rec.NetAmountMinor,
		&rec.VATAmountMinor,
		&rec.GrossAmountMinor,
		&rec.VATRateBps,
		&rec.TaxCountryCode,
		&rec.OSSApplied,
		&rec.CurrentPeriodStartMs,
		&rec.CurrentPeriodEndMs,
		&rec.GraceUntilMs,
		&rec.CancelAtPeriodEnd,
		&rec.CancelledAtMs,
		&rec.NextRetryAtMs,
		&rec.RetryCount,
		&rec.AnnualRenewalNotifiedMs,
		&rec.SEPAPrenotifiedAtMs,
		&rec.Version,
		&rec.CreatedAtMs,
		&rec.UpdatedAtMs,
	)
	if err != nil {
		return billing_models.SubscriptionRecord{}, err
	}
	rec.UserID = nullableInt64Ptr(uid)
	rec.PriceID = nullableStringPtr(priceID)
	rec.MandateID = nullableInt64Ptr(mandateID)
	return rec, nil
}

// FuncCreateOrUpdateSubscriptionTx creates (when rec.ID == 0) or atomically updates (incrementing version)
// a subscription record inside the caller's ACID transaction.
func FuncCreateOrUpdateSubscriptionTx(ctx context.Context, tx *sql.Tx, rec billing_models.SubscriptionRecord) (billing_models.SubscriptionRecord, error) {
	if tx == nil {
		return billing_models.SubscriptionRecord{}, billingNilTxErr()
	}

	if rec.ID == 0 {
		const insertQuery = `
			INSERT INTO billing.subscriptions (
				user_id, provider, plan_code, price_id, price_snapshot_json, tier, mode, status, mandate_id,
				currency, net_amount_minor, vat_amount_minor, gross_amount_minor,
				vat_rate_bps, tax_country_code, oss_applied, current_period_start_ms, current_period_end_ms,
				grace_until_ms, cancel_at_period_end, cancelled_at_ms, next_retry_at_ms,
				retry_count, annual_renewal_notified_at_ms, sepa_prenotified_at_ms,
				version, created_at_ms, updated_at_ms
			) VALUES (
				$1, lower(trim($2)), trim($3), $4::uuid, $5::jsonb, lower(trim($6)), trim($7), trim($8), $9,
				upper(trim($10)), $11, $12, $13,
				$14, upper(trim($15)), $16, $17, $18,
				$19, $20, $21, $22,
				$23, $24, $25,
				1, util.now_ms(), util.now_ms()
			)
			RETURNING ` + subscriptionSelectCols

		row := tx.QueryRowContext(
			ctx,
			insertQuery,
			toSQLNullInt64(rec.UserID),
			rec.Provider,
			rec.PlanCode,
			toSQLNullStringPtr(rec.PriceID),
			normalizeJSONBObject(rec.PriceSnapshotJSON),
			rec.Tier,
			rec.Mode,
			rec.Status,
			toSQLNullInt64(rec.MandateID),
			rec.Currency,
			rec.NetAmountMinor,
			rec.VATAmountMinor,
			rec.GrossAmountMinor,
			rec.VATRateBps,
			rec.TaxCountryCode,
			rec.OSSApplied,
			rec.CurrentPeriodStartMs,
			rec.CurrentPeriodEndMs,
			rec.GraceUntilMs,
			rec.CancelAtPeriodEnd,
			rec.CancelledAtMs,
			rec.NextRetryAtMs,
			rec.RetryCount,
			rec.AnnualRenewalNotifiedMs,
			rec.SEPAPrenotifiedAtMs,
		)
		out, err := scanSubscriptionRow(row)
		if err != nil {
			return billing_models.SubscriptionRecord{}, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Failed to create billing subscription.",
				err,
			)
		}
		return out, nil
	}

	var row *sql.Row
	if rec.Version > 0 {
		const updateVersionedQuery = `
			UPDATE billing.subscriptions
			SET status = $2,
			    mandate_id = COALESCE($3, mandate_id),
			    current_period_start_ms = $4,
			    current_period_end_ms = $5,
			    grace_until_ms = $6,
			    cancel_at_period_end = $7,
			    cancelled_at_ms = $8,
			    next_retry_at_ms = $9,
			    retry_count = $10,
			    annual_renewal_notified_at_ms = $11,
			    sepa_prenotified_at_ms = $12,
			    version = version + 1,
			    updated_at_ms = util.now_ms()
			WHERE id = $1
			  AND version = $13
			RETURNING ` + subscriptionSelectCols

		row = tx.QueryRowContext(
			ctx,
			updateVersionedQuery,
			rec.ID,
			strings.TrimSpace(rec.Status),
			toSQLNullInt64(rec.MandateID),
			rec.CurrentPeriodStartMs,
			rec.CurrentPeriodEndMs,
			rec.GraceUntilMs,
			rec.CancelAtPeriodEnd,
			rec.CancelledAtMs,
			rec.NextRetryAtMs,
			rec.RetryCount,
			rec.AnnualRenewalNotifiedMs,
			rec.SEPAPrenotifiedAtMs,
			rec.Version,
		)
	} else {
		const updateQuery = `
			UPDATE billing.subscriptions
			SET status = $2,
			    mandate_id = COALESCE($3, mandate_id),
			    current_period_start_ms = $4,
			    current_period_end_ms = $5,
			    grace_until_ms = $6,
			    cancel_at_period_end = $7,
			    cancelled_at_ms = $8,
			    next_retry_at_ms = $9,
			    retry_count = $10,
			    annual_renewal_notified_at_ms = $11,
			    sepa_prenotified_at_ms = $12,
			    version = version + 1,
			    updated_at_ms = util.now_ms()
			WHERE id = $1
			RETURNING ` + subscriptionSelectCols

		row = tx.QueryRowContext(
			ctx,
			updateQuery,
			rec.ID,
			strings.TrimSpace(rec.Status),
			toSQLNullInt64(rec.MandateID),
			rec.CurrentPeriodStartMs,
			rec.CurrentPeriodEndMs,
			rec.GraceUntilMs,
			rec.CancelAtPeriodEnd,
			rec.CancelledAtMs,
			rec.NextRetryAtMs,
			rec.RetryCount,
			rec.AnnualRenewalNotifiedMs,
			rec.SEPAPrenotifiedAtMs,
		)
	}
	out, err := scanSubscriptionRow(row)
	if err != nil {
		if numan_error.Is(err, sql.ErrNoRows) {
			if rec.Version > 0 {
				return billing_models.SubscriptionRecord{}, numan_error.NewConflict(
					numan_error.CodeConflict,
					"Subscription was modified concurrently.",
					err,
				)
			}
			return billing_models.SubscriptionRecord{}, numan_error.NewNotFound(
				numan_error.CodeBillingSubscriptionNotFound,
				"Subscription not found for update.",
				err,
			)
		}
		return billing_models.SubscriptionRecord{}, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Failed to update billing subscription.",
			err,
		)
	}
	return out, nil
}

// FuncGetSubscriptionByIDPG fetches a subscription by primary ID from the authoritative write primary.
func FuncGetSubscriptionByIDPG(ctx context.Context, subscriptionID int64) (*billing_models.SubscriptionRecord, error) {
	if subscriptionID <= 0 {
		return nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Valid subscription_id is required.", nil)
	}
	db := infradb.WriteDB()
	if db == nil {
		return nil, billingNilDBErr("write")
	}

	const query = `
		SELECT ` + subscriptionSelectCols + `
		FROM billing.subscriptions
		WHERE id = $1
		LIMIT 1`

	out, err := scanSubscriptionRow(db.QueryRowContext(ctx, query, subscriptionID))
	if err != nil {
		if numan_error.Is(err, sql.ErrNoRows) {
			return nil, numan_error.NewNotFound(
				numan_error.CodeBillingSubscriptionNotFound,
				"Subscription not found.",
				err,
			)
		}
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Failed to load billing subscription by ID.",
			err,
		)
	}
	return &out, nil
}

// FuncGetSubscriptionByExternalRefTx locates and row-locks a subscription via mandate or payment external reference inside tx.
func FuncGetSubscriptionByExternalRefTx(ctx context.Context, tx *sql.Tx, provider, externalRefID string) (*billing_models.SubscriptionRecord, error) {
	if tx == nil {
		return nil, billingNilTxErr()
	}
	trimmedRef := strings.TrimSpace(externalRefID)
	if trimmedRef == "" {
		return nil, numan_error.NewNotFound(numan_error.CodeBillingSubscriptionNotFound, "Subscription not found for external reference.", nil)
	}
	const query = `
		SELECT ` + subscriptionSelectCols + `
		FROM billing.subscriptions
		WHERE id = (
			SELECT sub_id FROM (
				SELECT s.id AS sub_id, s.updated_at_ms
				FROM billing.mandates m
				INNER JOIN billing.subscriptions s ON s.mandate_id = m.id
				WHERE m.provider = lower(trim($1))
				  AND m.external_mandate_ref = $2
				UNION ALL
				SELECT s.id AS sub_id, s.updated_at_ms
				FROM billing.payments p
				INNER JOIN billing.subscriptions s ON s.id = p.subscription_id
				WHERE p.provider = lower(trim($1))
				  AND p.external_payment_ref = $2
			) matched
			ORDER BY updated_at_ms DESC, sub_id DESC
			LIMIT 1
		)
		FOR UPDATE`

	out, err := scanSubscriptionRow(tx.QueryRowContext(ctx, query, provider, trimmedRef))
	if err != nil {
		if numan_error.Is(err, sql.ErrNoRows) {
			return nil, numan_error.NewNotFound(
				numan_error.CodeBillingSubscriptionNotFound,
				"Subscription not found for external reference.",
				err,
			)
		}
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Failed to lookup subscription by external reference.",
			err,
		)
	}
	return &out, nil
}
