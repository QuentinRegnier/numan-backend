package scheduler_service

import (
	"context"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/compliance_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/scheduler_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	repoPostgres "github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/gdpr_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// runGDPRAccountErasureSaga processes due compliance.erasure_requests (grace_until_ms <= now)
// through the resumable, idempotent multi-tier Account Erasure Saga in bounded batches.
func runGDPRAccountErasureSaga(ctx context.Context, cp scheduler_models.JobCheckpoint, trickle bool) (scheduler_models.JobCheckpoint, bool, error) {
	nowMs := domain.NowMillis()
	limit := variables.AccountErasureBatchSize
	if limit <= 0 {
		limit = 250
	}
	// Cap number of accounts processed per single scheduler tick to avoid starving other jobs
	maxAccounts := 25
	if limit < maxAccounts {
		maxAccounts = limit
	}
	if trickle {
		maxAccounts = 5
	}

	dueRequests, err := repoPostgres.FuncListDueErasureRequests(ctx, nowMs, maxAccounts)
	if err != nil {
		return cp, false, err
	}
	if len(dueRequests) == 0 {
		return cp, true, nil
	}

	var completedCount int64
	var failedCount int64
	var lastErr error

	for _, req := range dueRequests {
		if ctx.Err() != nil {
			return cp, false, ctx.Err()
		}
		updated, errSaga := gdpr_service.ExecuteAccountErasureSaga(ctx, req)
		if errSaga != nil {
			failedCount++
			lastErr = errSaga
			numan_log.Warn(ctx).
				Err(errSaga).
				Int64("erasure_request_id", req.ID).
				Int64("target_user_id", req.UserID).
				Str("stage", updated.State).
				Msg("Scheduler GDPR Erasure Saga : étape interrompue (reprise idempotente au prochain tick)")
		} else if updated.State == compliance_models.ErasureStateCompleted {
			completedCount++
			cp.ItemsDone++
		}
		if errPause := pauseIfTrickle(ctx, trickle); errPause != nil {
			return cp, false, errPause
		}
	}

	numan_log.Info(ctx).
		Int("due_found", len(dueRequests)).
		Int64("completed", completedCount).
		Int64("failed_retryable", failedCount).
		Msg("Scheduler GDPR : cycle Account Erasure Saga terminé")

	if failedCount > 0 && completedCount == 0 {
		return cp, false, lastErr
	}
	// If we filled the tick cap or had retryable failures, let the scheduler know more work remains.
	done := len(dueRequests) < maxAccounts && failedCount == 0
	return cp, done, nil
}
