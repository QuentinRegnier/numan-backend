package scheduler_service

import (
	"context"
	"net/http"
	"sync"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/scheduler_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg/metrics"
)

// Canonical billing scheduler job names.
const (
	JobBillingReconcilePendingSettlements = "billing_reconcile_pending_settlements"
	JobBillingReconcilePendingMandates    = "billing_reconcile_pending_mandates"
	JobBillingReconcilePendingRefunds     = "billing_reconcile_pending_refunds"
	JobBillingGracePeriodAndRetries       = "billing_grace_period_and_retries"
	JobBillingSubscriptionExpiration      = "billing_subscription_expiration"
	JobBillingLoiChatelAnnualReminders    = "billing_loi_chatel_annual_reminders"
	JobBillingSEPAPrenotifications        = "billing_sepa_prenotifications"
	JobBillingArchiveRetryPDFs            = "billing_archive_retry_pdfs"
	JobBillingReconcilePriceCacheOutbox   = "billing_reconcile_price_cache_outbox"
	JobBillingRecurringRenewals           = "billing_recurring_renewals"
	JobBillingExpiryReminders             = "billing_expiry_reminders"
)

// BillingReconciler defines the narrow reconciliation and compliance contract invoked by billing scheduler jobs.
type BillingReconciler interface {
	ReconcilePendingSettlements(ctx context.Context) (int, error)
	ReconcilePendingMandates(ctx context.Context) (int, error)
	ReconcilePendingRefunds(ctx context.Context) (int, error)
	ProcessGracePeriodAndRetries(ctx context.Context) (int, error)
	ExpireEndedSubscriptions(ctx context.Context) (int, error)
	SendLoiChatelAnnualReminders(ctx context.Context) (int, error)
	SendSEPAPrenotifications(ctx context.Context) (int, error)
	RetryPendingPDFArchives(ctx context.Context) (int, error)
	ReconcilePendingPriceCacheOutbox(ctx context.Context) (int, error)
	ProcessRecurringRenewals(ctx context.Context) (int, error)
	SendExpiryReminders(ctx context.Context) (int, error)
}

var (
	billingReconcilerMu sync.RWMutex
	billingReconciler   BillingReconciler
)

// SetBillingReconciler registers the active BillingReconciler implementation for billing scheduler jobs.
func SetBillingReconciler(r BillingReconciler) {
	billingReconcilerMu.Lock()
	billingReconciler = r
	billingReconcilerMu.Unlock()
}

func getBillingReconciler() BillingReconciler {
	billingReconcilerMu.RLock()
	defer billingReconcilerMu.RUnlock()
	return billingReconciler
}

// RegisterBillingJobs registers all 7 billing active-reconciliation, consumer-law, and vault-archiving jobs
// using LockScopeGlobalSQL so at most one pod globally executes each billing job concurrently.
func RegisterBillingJobs(eng *Engine) {
	if eng == nil {
		return
	}

	eng.Register(JobDefinition{
		Name:         JobBillingReconcilePendingSettlements,
		Category:     "billing",
		Description:  "Actively reconciles pending SEPA/card payment settlements against serverless/payment status queries",
		MinRegime:    scheduler_models.RegimeModerate,
		LockScope:    scheduler_models.LockScopeGlobalSQL,
		MinInterval:  10 * time.Minute,
		MaxStaleness: 1 * time.Hour,
		LockTTL:      5 * time.Minute,
		Essential:    true,
		Fn: runBillingReconcilerJob(JobBillingReconcilePendingSettlements, func(ctx context.Context, r BillingReconciler) (int, error) {
			return r.ReconcilePendingSettlements(ctx)
		}),
	})

	eng.Register(JobDefinition{
		Name:         JobBillingReconcilePendingMandates,
		Category:     "billing",
		Description:  "Actively reconciles pending SEPA direct debit mandates against serverless/payment status queries",
		MinRegime:    scheduler_models.RegimeModerate,
		LockScope:    scheduler_models.LockScopeGlobalSQL,
		MinInterval:  15 * time.Minute,
		MaxStaleness: 2 * time.Hour,
		LockTTL:      5 * time.Minute,
		Essential:    true,
		Fn: runBillingReconcilerJob(JobBillingReconcilePendingMandates, func(ctx context.Context, r BillingReconciler) (int, error) {
			return r.ReconcilePendingMandates(ctx)
		}),
	})

	eng.Register(JobDefinition{
		Name:         JobBillingReconcilePendingRefunds,
		Category:     "billing",
		Description:  "Safely reconciles pending and ambiguous refund reservations via read-only PSP status queries without re-issuing refunds",
		MinRegime:    scheduler_models.RegimeModerate,
		LockScope:    scheduler_models.LockScopeGlobalSQL,
		MinInterval:  10 * time.Minute,
		MaxStaleness: 1 * time.Hour,
		LockTTL:      5 * time.Minute,
		Essential:    true,
		Fn: runBillingReconcilerJob(JobBillingReconcilePendingRefunds, func(ctx context.Context, r BillingReconciler) (int, error) {
			return r.ReconcilePendingRefunds(ctx)
		}),
	})

	eng.Register(JobDefinition{
		Name:         JobBillingGracePeriodAndRetries,
		Category:     "billing",
		Description:  "Processes subscriptions in SEPA grace period, retries recoverable failures, and suspends expired grace windows",
		MinRegime:    scheduler_models.RegimeModerate,
		LockScope:    scheduler_models.LockScopeGlobalSQL,
		MinInterval:  15 * time.Minute,
		MaxStaleness: 1 * time.Hour,
		LockTTL:      5 * time.Minute,
		Essential:    true,
		Fn: runBillingReconcilerJob(JobBillingGracePeriodAndRetries, func(ctx context.Context, r BillingReconciler) (int, error) {
			return r.ProcessGracePeriodAndRetries(ctx)
		}),
	})

	eng.Register(JobDefinition{
		Name:         JobBillingSubscriptionExpiration,
		Category:     "billing",
		Description:  "Expires ended subscriptions and atomically downgrades L1/L2/L3 entitlements with WebSocket notification",
		MinRegime:    scheduler_models.RegimeModerate,
		LockScope:    scheduler_models.LockScopeGlobalSQL,
		MinInterval:  15 * time.Minute,
		MaxStaleness: 1 * time.Hour,
		LockTTL:      5 * time.Minute,
		Essential:    true,
		Fn: runBillingReconcilerJob(JobBillingSubscriptionExpiration, func(ctx context.Context, r BillingReconciler) (int, error) {
			return r.ExpireEndedSubscriptions(ctx)
		}),
	})

	eng.Register(JobDefinition{
		Name:         JobBillingLoiChatelAnnualReminders,
		Category:     "billing",
		Description:  "Dispatches mandatory French Loi Chatel (Code conso. L.215-1) annual auto-renewal reminders",
		MinRegime:    scheduler_models.RegimeIdle,
		LockScope:    scheduler_models.LockScopeGlobalSQL,
		MinInterval:  6 * time.Hour,
		MaxStaleness: 24 * time.Hour,
		LockTTL:      10 * time.Minute,
		Essential:    true,
		Fn: runBillingReconcilerJob(JobBillingLoiChatelAnnualReminders, func(ctx context.Context, r BillingReconciler) (int, error) {
			return r.SendLoiChatelAnnualReminders(ctx)
		}),
	})

	eng.Register(JobDefinition{
		Name:         JobBillingSEPAPrenotifications,
		Category:     "billing",
		Description:  "Dispatches mandatory SEPA pre-notifications (amount, RUM, due date) prior to recurring debits",
		MinRegime:    scheduler_models.RegimeIdle,
		LockScope:    scheduler_models.LockScopeGlobalSQL,
		MinInterval:  6 * time.Hour,
		MaxStaleness: 24 * time.Hour,
		LockTTL:      10 * time.Minute,
		Essential:    true,
		Fn: runBillingReconcilerJob(JobBillingSEPAPrenotifications, func(ctx context.Context, r BillingReconciler) (int, error) {
			return r.SendSEPAPrenotifications(ctx)
		}),
	})

	eng.Register(JobDefinition{
		Name:         JobBillingArchiveRetryPDFs,
		Category:     "billing",
		Description:  "Retries pending or failed invoice and credit-note PDF uploads to the dedicated MinIO billing vault",
		MinRegime:    scheduler_models.RegimeModerate,
		LockScope:    scheduler_models.LockScopeGlobalSQL,
		MinInterval:  10 * time.Minute,
		MaxStaleness: 1 * time.Hour,
		LockTTL:      5 * time.Minute,
		Essential:    true,
		Fn: runBillingReconcilerJob(JobBillingArchiveRetryPDFs, func(ctx context.Context, r BillingReconciler) (int, error) {
			return r.RetryPendingPDFArchives(ctx)
		}),
	})

	eng.Register(JobDefinition{
		Name:         JobBillingReconcilePriceCacheOutbox,
		Category:     "billing",
		Description:  "Drains pending transactional price_cache_outbox events for crash-safe Redis invalidation and multi-replica convergence",
		MinRegime:    scheduler_models.RegimePeak,
		LockScope:    scheduler_models.LockScopeGlobalSQL,
		MinInterval:  30 * time.Second,
		MaxStaleness: 2 * time.Minute,
		LockTTL:      1 * time.Minute,
		Essential:    true,
		Fn: runBillingReconcilerJob(JobBillingReconcilePriceCacheOutbox, func(ctx context.Context, r BillingReconciler) (int, error) {
			return r.ReconcilePendingPriceCacheOutbox(ctx)
		}),
	})

	eng.Register(JobDefinition{
		Name:         JobBillingRecurringRenewals,
		Category:     "billing",
		Description:  "Initiates idempotent off-session recurring debits for active subscriptions reaching period end",
		MinRegime:    scheduler_models.RegimeModerate,
		LockScope:    scheduler_models.LockScopeGlobalSQL,
		MinInterval:  10 * time.Minute,
		MaxStaleness: 1 * time.Hour,
		LockTTL:      5 * time.Minute,
		Essential:    true,
		Fn: runBillingReconcilerJob(JobBillingRecurringRenewals, func(ctx context.Context, r BillingReconciler) (int, error) {
			return r.ProcessRecurringRenewals(ctx)
		}),
	})

	eng.Register(JobDefinition{
		Name:         JobBillingExpiryReminders,
		Category:     "billing",
		Description:  "Dispatches hot-swappable pre-expiry email alerts for non-renewing passes and cancelled-at-period-end subscriptions",
		MinRegime:    scheduler_models.RegimeIdle,
		LockScope:    scheduler_models.LockScopeGlobalSQL,
		MinInterval:  6 * time.Hour,
		MaxStaleness: 24 * time.Hour,
		LockTTL:      10 * time.Minute,
		Essential:    true,
		Fn: runBillingReconcilerJob(JobBillingExpiryReminders, func(ctx context.Context, r BillingReconciler) (int, error) {
			return r.SendExpiryReminders(ctx)
		}),
	})
}

func runBillingReconcilerJob(jobName string, fn func(context.Context, BillingReconciler) (int, error)) JobFunc {
	return func(ctx context.Context, cp scheduler_models.JobCheckpoint, trickle bool) (scheduler_models.JobCheckpoint, bool, error) {
		if err := ctx.Err(); err != nil {
			metrics.RecordBillingReconciliation(jobName, "preempted")
			return cp, false, err
		}

		rec := getBillingReconciler()
		if rec == nil {
			metrics.RecordBillingReconciliation(jobName, "unconfigured")
			numan_log.Warn(ctx).Job(jobName).Msg("billing_reconciler_not_configured")
			return cp, true, numan_error.NewAppError(
				http.StatusServiceUnavailable,
				numan_error.CodeServiceUnavailable,
				"Billing reconciler is not configured.",
				nil,
			)
		}

		if err := pauseIfTrickle(ctx, trickle); err != nil {
			metrics.RecordBillingReconciliation(jobName, "preempted")
			return cp, false, err
		}

		processed, err := fn(ctx, rec)
		if processed > 0 {
			cp.ItemsDone += int64(processed)
		}
		if err != nil {
			if numan_error.Is(err, context.Canceled) || numan_error.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
				metrics.RecordBillingReconciliation(jobName, "preempted")
				numan_log.Warn(ctx).Err(err).Job(jobName).Int("processed", processed).Msg("billing_job_preempted")
				return cp, false, err
			}
			metrics.RecordBillingReconciliation(jobName, "error")
			numan_log.Error(ctx).Err(err).Job(jobName).Int("processed", processed).Msg("billing_job_failed")
			return cp, true, err
		}

		metrics.RecordBillingReconciliation(jobName, "ok")
		numan_log.Info(ctx).Job(jobName).Int("processed", processed).Msg("billing_job_completed")
		return cp, true, nil
	}
}
