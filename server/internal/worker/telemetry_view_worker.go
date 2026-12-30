package worker

import (
	"context"
	"time"

	json "github.com/goccy/go-json"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/telemetry_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	repoRedis "github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/telemetry_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// startTelemetryViewWorker consomme en continu la file persistante Redis WorkerQueueTelemetryViews
// afin d'exécuter de manière asynchrone l'évaluation des vues (patch L1 view_count, LangWeights,
// réévaluation MOST Cache / AuthorPostWindows / HashtagCanon et enfilage Write-Behind SQL/Mongo).
func startTelemetryViewWorker(ctx context.Context) {
	numan_log.Info(ctx).Worker("telemetry_view_worker").Msg("telemetry_view_worker_starting")

	go func() {
		for {
			select {
			case <-ctx.Done():
				numan_log.Info(ctx).Worker("telemetry_view_worker").Msg("telemetry_view_worker_stopped")
				return
			default:
				if repoRedis.WorkerQueue == nil || !repoRedis.WorkerQueue.IsReady() {
					time.Sleep(500 * time.Millisecond)
					continue
				}
				rawJob, errPop := repoRedis.WorkerQueue.BLPop(ctx, variables.WorkerQueueTelemetryViews, 2*time.Second)
				if errPop != nil {
					continue
				}
				var job telemetry_models.TelemetryViewJobPayload
				if errDec := json.Unmarshal([]byte(rawJob), &job); errDec != nil {
					numan_log.Error(ctx).Err(errDec).Worker("telemetry_view_worker").Dep(numan_log.DepRedis).Msg("telemetry_view_job_unmarshal_failed")
					continue
				}
				if blocked, errBlk := cache_service.IsUserBlockedForWorker(ctx, job.CallerID); errBlk == nil && blocked {
					continue
				}
				if errProc := telemetry_service.ProcessTelemetryViewJob(ctx, job); errProc != nil {
					numan_log.Warn(ctx).Err(errProc).Worker("telemetry_view_worker").Int64(numan_log.LogKeyUserID, job.CallerID).Int("batch_size", len(job.Events)).Msg("telemetry_view_job_process_failed")
				}
			}
		}
	}()
}
