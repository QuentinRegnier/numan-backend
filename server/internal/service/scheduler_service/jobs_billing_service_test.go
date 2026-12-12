package scheduler_service_test

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/scheduler_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/scheduler_service"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type stubBillingReconciler struct {
	settlementsFn func(ctx context.Context) (int, error)
	mandatesFn    func(ctx context.Context) (int, error)
	graceFn       func(ctx context.Context) (int, error)
	expireFn      func(ctx context.Context) (int, error)
	chatelFn      func(ctx context.Context) (int, error)
	sepaFn        func(ctx context.Context) (int, error)
	archiveFn     func(ctx context.Context) (int, error)

	mu    sync.Mutex
	calls map[string]int
}

func newStubBillingReconciler() *stubBillingReconciler {
	return &stubBillingReconciler{calls: make(map[string]int)}
}

func (s *stubBillingReconciler) inc(name string) {
	s.mu.Lock()
	s.calls[name]++
	s.mu.Unlock()
}

func (s *stubBillingReconciler) count(name string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls[name]
}

func (s *stubBillingReconciler) ReconcilePendingSettlements(ctx context.Context) (int, error) {
	s.inc(scheduler_service.JobBillingReconcilePendingSettlements)
	if s.settlementsFn != nil {
		return s.settlementsFn(ctx)
	}
	return 2, nil
}

func (s *stubBillingReconciler) ReconcilePendingMandates(ctx context.Context) (int, error) {
	s.inc(scheduler_service.JobBillingReconcilePendingMandates)
	if s.mandatesFn != nil {
		return s.mandatesFn(ctx)
	}
	return 1, nil
}

func (s *stubBillingReconciler) ReconcilePendingRefunds(ctx context.Context) (int, error) {
	s.inc(scheduler_service.JobBillingReconcilePendingRefunds)
	return 2, nil
}

func (s *stubBillingReconciler) ProcessGracePeriodAndRetries(ctx context.Context) (int, error) {
	s.inc(scheduler_service.JobBillingGracePeriodAndRetries)
	if s.graceFn != nil {
		return s.graceFn(ctx)
	}
	return 3, nil
}

func (s *stubBillingReconciler) ExpireEndedSubscriptions(ctx context.Context) (int, error) {
	s.inc(scheduler_service.JobBillingSubscriptionExpiration)
	if s.expireFn != nil {
		return s.expireFn(ctx)
	}
	return 4, nil
}

func (s *stubBillingReconciler) SendLoiChatelAnnualReminders(ctx context.Context) (int, error) {
	s.inc(scheduler_service.JobBillingLoiChatelAnnualReminders)
	if s.chatelFn != nil {
		return s.chatelFn(ctx)
	}
	return 5, nil
}

func (s *stubBillingReconciler) SendSEPAPrenotifications(ctx context.Context) (int, error) {
	s.inc(scheduler_service.JobBillingSEPAPrenotifications)
	if s.sepaFn != nil {
		return s.sepaFn(ctx)
	}
	return 6, nil
}

func (s *stubBillingReconciler) RetryPendingPDFArchives(ctx context.Context) (int, error) {
	s.inc(scheduler_service.JobBillingArchiveRetryPDFs)
	if s.archiveFn != nil {
		return s.archiveFn(ctx)
	}
	return 7, nil
}

func (s *stubBillingReconciler) ReconcilePendingPriceCacheOutbox(ctx context.Context) (int, error) {
	s.inc(scheduler_service.JobBillingReconcilePriceCacheOutbox)
	return 1, nil
}

func (s *stubBillingReconciler) ProcessRecurringRenewals(ctx context.Context) (int, error) {
	s.inc(scheduler_service.JobBillingRecurringRenewals)
	return 2, nil
}

func (s *stubBillingReconciler) SendExpiryReminders(ctx context.Context) (int, error) {
	s.inc(scheduler_service.JobBillingExpiryReminders)
	return 3, nil
}

func TestRegisterBillingJobs_AllSevenRegisteredWithGlobalSQLLock(t *testing.T) {
	_ = test.SetupTestRedis(t)

	// Safe no-op on nil engine
	scheduler_service.RegisterBillingJobs(nil)

	eng := scheduler_service.NewEngine("dc-fr-1", scheduler_service.DefaultRegimeConfig(), nil)
	scheduler_service.RegisterBillingJobs(eng)

	ov := eng.StatusSnapshot(context.Background())
	require.Len(t, ov.Jobs, 11)

	expectedJobs := map[string]bool{
		scheduler_service.JobBillingReconcilePendingSettlements: false,
		scheduler_service.JobBillingReconcilePendingMandates:    false,
		scheduler_service.JobBillingReconcilePendingRefunds:     false,
		scheduler_service.JobBillingGracePeriodAndRetries:       false,
		scheduler_service.JobBillingSubscriptionExpiration:      false,
		scheduler_service.JobBillingLoiChatelAnnualReminders:    false,
		scheduler_service.JobBillingSEPAPrenotifications:        false,
		scheduler_service.JobBillingArchiveRetryPDFs:            false,
		scheduler_service.JobBillingReconcilePriceCacheOutbox:   false,
		scheduler_service.JobBillingRecurringRenewals:           false,
		scheduler_service.JobBillingExpiryReminders:             false,
	}

	for _, j := range ov.Jobs {
		require.NoError(t, j.Validate())
		assert.Equal(t, "billing", j.Category)
		assert.Equal(t, scheduler_models.LockScopeGlobalSQL, j.LockScope)
		_, known := expectedJobs[j.Name]
		require.True(t, known, "unexpected billing job registered: %s", j.Name)
		expectedJobs[j.Name] = true
	}

	for name, seen := range expectedJobs {
		assert.True(t, seen, "missing billing job: %s", name)
	}
}

func TestBillingJobs_IdempotentExecutionAcrossAllSevenJobs(t *testing.T) {
	_ = test.SetupTestRedis(t)
	ctx := context.Background()

	rec := newStubBillingReconciler()
	scheduler_service.SetBillingReconciler(rec)
	t.Cleanup(func() { scheduler_service.SetBillingReconciler(nil) })

	eng := scheduler_service.NewEngine("dc-fr-1", scheduler_service.DefaultRegimeConfig(), nil)
	scheduler_service.RegisterBillingJobs(eng)

	allJobs := []string{
		scheduler_service.JobBillingReconcilePendingSettlements,
		scheduler_service.JobBillingReconcilePendingMandates,
		scheduler_service.JobBillingReconcilePendingRefunds,
		scheduler_service.JobBillingGracePeriodAndRetries,
		scheduler_service.JobBillingSubscriptionExpiration,
		scheduler_service.JobBillingLoiChatelAnnualReminders,
		scheduler_service.JobBillingSEPAPrenotifications,
		scheduler_service.JobBillingArchiveRetryPDFs,
	}

	for _, jobName := range allJobs {
		// Run twice to confirm clean idempotent re-execution.
		st1, err1 := eng.TriggerJob(ctx, jobName, true)
		require.NoError(t, err1, "first run of %s", jobName)
		assert.Equal(t, "completed", st1.Status)
		assert.Equal(t, float64(100), st1.ProgressPct)
		assert.Empty(t, st1.LastError)

		st2, err2 := eng.TriggerJob(ctx, jobName, true)
		require.NoError(t, err2, "second run of %s", jobName)
		assert.Equal(t, "completed", st2.Status)
		assert.Equal(t, 2, rec.count(jobName))
	}
}

func TestBillingJobs_GlobalSQLLockPreventsConcurrentReplicaExecution(t *testing.T) {
	_ = test.SetupTestRedis(t)
	ctx := context.Background()

	entered := make(chan struct{})
	release := make(chan struct{})
	var running atomic.Int32
	var maxConcurrent atomic.Int32
	var totalRuns atomic.Int32

	rec := newStubBillingReconciler()
	rec.settlementsFn = func(ctx context.Context) (int, error) {
		cur := running.Add(1)
		defer running.Add(-1)
		totalRuns.Add(1)
		for {
			prev := maxConcurrent.Load()
			if cur <= prev || maxConcurrent.CompareAndSwap(prev, cur) {
				break
			}
		}
		select {
		case entered <- struct{}{}:
		default:
		}
		<-release
		return 1, nil
	}

	scheduler_service.SetBillingReconciler(rec)
	t.Cleanup(func() { scheduler_service.SetBillingReconciler(nil) })

	// Two independent scheduler engines simulating 2 Kubernetes worker replicas.
	engReplica1 := scheduler_service.NewEngine("dc-fr-1", scheduler_service.DefaultRegimeConfig(), nil)
	engReplica2 := scheduler_service.NewEngine("dc-de-1", scheduler_service.DefaultRegimeConfig(), nil)
	scheduler_service.RegisterBillingJobs(engReplica1)
	scheduler_service.RegisterBillingJobs(engReplica2)

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, err := engReplica1.TriggerJob(ctx, scheduler_service.JobBillingReconcilePendingSettlements, true)
		assert.NoError(t, err)
	}()

	// Wait until Replica 1 holds the distributed lock and is actively executing.
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for replica 1 to enter billing job")
	}

	// Replica 2 attempts to execute the exact same billing job while Replica 1 holds the lock.
	stReplica2, err2 := engReplica2.TriggerJob(ctx, scheduler_service.JobBillingReconcilePendingSettlements, true)
	require.NoError(t, err2)
	assert.Equal(t, "idle", stReplica2.Status, "replica 2 must NOT run the job while replica 1 holds the lock")

	close(release)
	wg.Wait()

	assert.Equal(t, int32(1), maxConcurrent.Load(), "concurrent execution across replicas must be strictly prevented")
	assert.Equal(t, int32(1), totalRuns.Load(), "only the lock holder may execute the billing job")
}

func TestBillingJobs_PreemptionCheckpointRecoveryAndErrorReporting(t *testing.T) {
	_ = test.SetupTestRedis(t)
	ctx := context.Background()

	t.Run("UnconfiguredReconcilerReportsFailure", func(t *testing.T) {
		scheduler_service.SetBillingReconciler(nil)
		eng := scheduler_service.NewEngine("dc-fr-1", scheduler_service.DefaultRegimeConfig(), nil)
		scheduler_service.RegisterBillingJobs(eng)

		st, err := eng.TriggerJob(ctx, scheduler_service.JobBillingArchiveRetryPDFs, true)
		require.NoError(t, err)
		assert.Equal(t, "failed", st.Status)
		assert.Contains(t, st.LastError, numan_error.CodeServiceUnavailable)
	})

	t.Run("PreemptionPreservesCheckpointAndRecoversOnNextRun", func(t *testing.T) {
		var attempt atomic.Int32
		rec := newStubBillingReconciler()
		rec.archiveFn = func(ctx context.Context) (int, error) {
			if attempt.Add(1) == 1 {
				return 3, context.Canceled
			}
			return 2, nil
		}
		scheduler_service.SetBillingReconciler(rec)
		t.Cleanup(func() { scheduler_service.SetBillingReconciler(nil) })

		eng := scheduler_service.NewEngine("dc-fr-1", scheduler_service.DefaultRegimeConfig(), nil)
		scheduler_service.RegisterBillingJobs(eng)

		stPreempted, err := eng.TriggerJob(ctx, scheduler_service.JobBillingArchiveRetryPDFs, true)
		require.NoError(t, err)
		assert.Equal(t, "preempted", stPreempted.Status)
		assert.Equal(t, int64(1), stPreempted.PreemptedCount)
		assert.Equal(t, int64(3), stPreempted.Checkpoint.ItemsDone)

		stRecovered, err := eng.TriggerJob(ctx, scheduler_service.JobBillingArchiveRetryPDFs, true)
		require.NoError(t, err)
		assert.Equal(t, "completed", stRecovered.Status)
		assert.Equal(t, float64(100), stRecovered.ProgressPct)
		assert.Empty(t, stRecovered.LastError)
	})

	t.Run("ReconcilerErrorCapturedInJobStatus", func(t *testing.T) {
		rec := newStubBillingReconciler()
		rec.mandatesFn = func(ctx context.Context) (int, error) {
			return 1, numan_error.NewAppError(502, numan_error.CodeBillingPaymentGatewayError, "Payment gateway unavailable.", nil)
		}
		scheduler_service.SetBillingReconciler(rec)
		t.Cleanup(func() { scheduler_service.SetBillingReconciler(nil) })

		eng := scheduler_service.NewEngine("dc-fr-1", scheduler_service.DefaultRegimeConfig(), nil)
		scheduler_service.RegisterBillingJobs(eng)

		st, err := eng.TriggerJob(ctx, scheduler_service.JobBillingReconcilePendingMandates, true)
		require.NoError(t, err)
		assert.Equal(t, "failed", st.Status)
		assert.Contains(t, st.LastError, numan_error.CodeBillingPaymentGatewayError)
		assert.Equal(t, int64(1), st.Checkpoint.ItemsDone)
	})
}
