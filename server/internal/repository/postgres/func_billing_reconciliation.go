package postgres

import (
	"context"
	"net/http"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/billing_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	infradb "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/postgres"
)

func clampReconLimit(limit int) int {
	if limit <= 0 || limit > 500 {
		return 100
	}
	return limit
}

// FuncListStalePendingPaymentsPG returns initiated/pending_settlement payments not updated since olderThanMs.
func FuncListStalePendingPaymentsPG(ctx context.Context, olderThanMs int64, limit int) ([]billing_models.PaymentRecord, error) {
	db := infradb.WriteDB()
	if db == nil {
		return nil, billingNilDBErr("write")
	}
	const query = `
		SELECT ` + paymentSelectCols + `
		FROM billing.payments
		WHERE status IN ('initiated', 'pending_settlement')
		  AND updated_at_ms <= $1
		ORDER BY updated_at_ms ASC, id ASC
		LIMIT $2`

	rows, err := db.QueryContext(ctx, query, olderThanMs, clampReconLimit(limit))
	if err != nil {
		return nil, numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Failed to list stale pending payments.", err)
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil {
			numan_log.Warn(ctx).Err(closeErr).Dep(numan_log.DepPostgres).Msg("billing_stale_payments_rows_close_failed")
		}
	}()

	results := make([]billing_models.PaymentRecord, 0)
	for rows.Next() {
		rec, scanErr := scanPaymentRow(rows)
		if scanErr != nil {
			return nil, numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Failed to scan stale pending payment.", scanErr)
		}
		results = append(results, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Failed while iterating stale pending payments.", err)
	}
	return results, nil
}

// FuncListStalePendingMandatesPG returns pending mandates not updated since olderThanMs.
func FuncListStalePendingMandatesPG(ctx context.Context, olderThanMs int64, limit int) ([]billing_models.MandateRecord, error) {
	db := infradb.WriteDB()
	if db == nil {
		return nil, billingNilDBErr("write")
	}
	const query = `
		SELECT ` + mandateSelectCols + `
		FROM billing.mandates
		WHERE status = 'pending'
		  AND updated_at_ms <= $1
		ORDER BY updated_at_ms ASC, id ASC
		LIMIT $2`

	rows, err := db.QueryContext(ctx, query, olderThanMs, clampReconLimit(limit))
	if err != nil {
		return nil, numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Failed to list stale pending mandates.", err)
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil {
			numan_log.Warn(ctx).Err(closeErr).Dep(numan_log.DepPostgres).Msg("billing_stale_mandates_rows_close_failed")
		}
	}()

	results := make([]billing_models.MandateRecord, 0)
	for rows.Next() {
		rec, scanErr := scanMandateRow(rows)
		if scanErr != nil {
			return nil, numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Failed to scan stale pending mandate.", scanErr)
		}
		results = append(results, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Failed while iterating stale pending mandates.", err)
	}
	return results, nil
}

func querySubscriptionReconList(ctx context.Context, query string, logKey string, args ...any) ([]billing_models.SubscriptionRecord, error) {
	db := infradb.WriteDB()
	if db == nil {
		return nil, billingNilDBErr("write")
	}
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Failed to query billing subscription reconciliation list.", err)
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil {
			numan_log.Warn(ctx).Err(closeErr).Dep(numan_log.DepPostgres).Msg(logKey)
		}
	}()

	results := make([]billing_models.SubscriptionRecord, 0)
	for rows.Next() {
		rec, scanErr := scanSubscriptionRow(rows)
		if scanErr != nil {
			return nil, numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Failed to scan billing subscription reconciliation row.", scanErr)
		}
		results = append(results, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Failed while iterating billing subscription reconciliation rows.", err)
	}
	return results, nil
}

// FuncListExpiredGraceSubscriptionsPG returns grace_period subscriptions whose grace_until_ms <= nowMs.
func FuncListExpiredGraceSubscriptionsPG(ctx context.Context, nowMs int64, limit int) ([]billing_models.SubscriptionRecord, error) {
	const query = `
		SELECT ` + subscriptionSelectCols + `
		FROM billing.subscriptions
		WHERE status = 'grace_period'
		  AND grace_until_ms > 0
		  AND grace_until_ms <= $1
		ORDER BY grace_until_ms ASC, id ASC
		LIMIT $2`
	return querySubscriptionReconList(ctx, query, "billing_expired_grace_rows_close_failed", nowMs, clampReconLimit(limit))
}

// FuncListRetryDueSubscriptionsPG returns grace_period subscriptions due for automatic retry.
func FuncListRetryDueSubscriptionsPG(ctx context.Context, nowMs int64, maxRetries int, limit int) ([]billing_models.SubscriptionRecord, error) {
	const query = `
		SELECT ` + subscriptionSelectCols + `
		FROM billing.subscriptions
		WHERE status = 'grace_period'
		  AND next_retry_at_ms > 0
		  AND next_retry_at_ms <= $1
		  AND retry_count < $2
		ORDER BY next_retry_at_ms ASC, id ASC
		LIMIT $3`
	return querySubscriptionReconList(ctx, query, "billing_retry_due_rows_close_failed", nowMs, maxRetries, clampReconLimit(limit))
}

// FuncListExpiredSubscriptionsPG returns cancelled_at_period_end or one_off active subscriptions past current_period_end_ms.
func FuncListExpiredSubscriptionsPG(ctx context.Context, nowMs int64, limit int) ([]billing_models.SubscriptionRecord, error) {
	const query = `
		SELECT ` + subscriptionSelectCols + `
		FROM billing.subscriptions
		WHERE ((status = 'cancelled_at_period_end') OR (status = 'active' AND mode = 'one_off'))
		  AND current_period_end_ms > 0
		  AND current_period_end_ms <= $1
		ORDER BY current_period_end_ms ASC, id ASC
		LIMIT $2`
	return querySubscriptionReconList(ctx, query, "billing_expired_subs_rows_close_failed", nowMs, clampReconLimit(limit))
}

// FuncListAnnualRenewalReminderDuePG returns active annual recurring subscriptions due for Loi Chatel renewal reminder.
// Filters annual subscriptions and non-anonymized users directly in SQL so monthly/anonymized rows cannot starve LIMIT batches.
func FuncListAnnualRenewalReminderDuePG(ctx context.Context, windowStartMs, windowEndMs int64, limit int) ([]billing_models.SubscriptionRecord, error) {
	const query = `
		SELECT ` + subscriptionSelectCols + `
		FROM billing.subscriptions
		WHERE status = 'active'
		  AND mode = 'recurring'
		  AND user_id IS NOT NULL
		  AND cancel_at_period_end = false
		  AND current_period_end_ms >= $1
		  AND current_period_end_ms <= $2
		  AND annual_renewal_notified_at_ms < current_period_start_ms
		  AND (
			lower(plan_code) LIKE '%annual%'
			OR lower(plan_code) LIKE '%year%'
			OR (current_period_start_ms > 0 AND (current_period_end_ms - current_period_start_ms) >= 25920000000)
		  )
		ORDER BY current_period_end_ms ASC, id ASC
		LIMIT $3`
	return querySubscriptionReconList(ctx, query, "billing_annual_renewal_rows_close_failed", windowStartMs, windowEndMs, clampReconLimit(limit))
}

// FuncListSEPAPrenotificationDuePG returns active recurring SEPA subscriptions due for pre-debit notification.
func FuncListSEPAPrenotificationDuePG(ctx context.Context, windowStartMs, windowEndMs int64, limit int) ([]billing_models.SubscriptionRecord, error) {
	const query = `
		SELECT ` + subscriptionSelectCols + `
		FROM billing.subscriptions
		WHERE status = 'active'
		  AND mode = 'recurring'
		  AND user_id IS NOT NULL
		  AND cancel_at_period_end = false
		  AND mandate_id IS NOT NULL
		  AND current_period_end_ms >= $1
		  AND current_period_end_ms <= $2
		  AND sepa_prenotified_at_ms < current_period_start_ms
		ORDER BY current_period_end_ms ASC, id ASC
		LIMIT $3`
	return querySubscriptionReconList(ctx, query, "billing_sepa_prenotif_rows_close_failed", windowStartMs, windowEndMs, clampReconLimit(limit))
}

// FuncListSubscriptionsDueForRenewalPG returns active recurring subscriptions whose current period has ended,
// have an active mandate, are NOT marked cancel_at_period_end, and do not already have an in-flight renewal payment.
func FuncListSubscriptionsDueForRenewalPG(ctx context.Context, nowMs int64, limit int) ([]billing_models.SubscriptionRecord, error) {
	const query = `
		SELECT ` + subscriptionSelectCols + `
		FROM billing.subscriptions
		WHERE status = 'active'
		  AND mode = 'recurring'
		  AND user_id IS NOT NULL
		  AND cancel_at_period_end = false
		  AND mandate_id IS NOT NULL
		  AND current_period_end_ms > 0
		  AND current_period_end_ms <= $1
		  AND EXISTS (
			SELECT 1 FROM billing.mandates m
			WHERE m.id = billing.subscriptions.mandate_id
			  AND m.status = 'active'
		  )
		  AND NOT EXISTS (
			SELECT 1 FROM billing.payments p
			WHERE p.subscription_id = billing.subscriptions.id
			  AND p.idempotency_key = ('renewal:' || billing.subscriptions.id::text || ':' || billing.subscriptions.current_period_end_ms::text)
		  )
		ORDER BY current_period_end_ms ASC, id ASC
		LIMIT $2`
	return querySubscriptionReconList(ctx, query, "billing_renewal_due_rows_close_failed", nowMs, clampReconLimit(limit))
}

// FuncListExpiryReminderDuePG returns non-renewing passes (one_off) and cancelled_at_period_end subscriptions
// expiring between nowMs and windowEndMs that have not yet received an expiry reminder for the current period.
func FuncListExpiryReminderDuePG(ctx context.Context, nowMs, windowEndMs int64, limit int) ([]billing_models.SubscriptionRecord, error) {
	const query = `
		SELECT ` + subscriptionSelectCols + `
		FROM billing.subscriptions
		WHERE ((status = 'cancelled_at_period_end') OR (status = 'active' AND mode = 'one_off'))
		  AND user_id IS NOT NULL
		  AND current_period_end_ms > $1
		  AND current_period_end_ms <= $2
		  AND expiry_reminder_sent_at_ms < GREATEST(current_period_start_ms, 1)
		ORDER BY current_period_end_ms ASC, id ASC
		LIMIT $3`
	return querySubscriptionReconList(ctx, query, "billing_expiry_reminder_rows_close_failed", nowMs, windowEndMs, clampReconLimit(limit))
}

// FuncMarkExpiryReminderSentPG atomically stamps expiry_reminder_sent_at_ms on a subscription.
func FuncMarkExpiryReminderSentPG(ctx context.Context, subscriptionID, sentAtMs int64) error {
	if subscriptionID <= 0 || sentAtMs <= 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Valid subscription_id and sent_at_ms are required.", nil)
	}
	db := infradb.WriteDB()
	if db == nil {
		return billingNilDBErr("write")
	}
	const query = `
		UPDATE billing.subscriptions
		SET expiry_reminder_sent_at_ms = $2,
		    updated_at_ms = util.now_ms()
		WHERE id = $1`
	if _, err := db.ExecContext(ctx, query, subscriptionID, sentAtMs); err != nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Failed to mark subscription expiry reminder sent.",
			err,
		)
	}
	return nil
}
