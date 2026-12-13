package scheduler_service

import (
	"context"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/scheduler_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/vision_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// RegisterVisionJobs enregistre les jobs idempotents d'indexation visuelle (SHA-256, PDQ, ORB, rebuild NVMe)
// et d'intégrité S3 dans l'unique Activity-Aware Scheduler (zéro second scheduler).
func RegisterVisionJobs(eng *Engine) {
	if eng == nil {
		return
	}

	// 1. media.compute_sha256 : rattrapage / backfill des médias historiques sans blob_id
	eng.Register(JobDefinition{
		Name:         "media.compute_sha256",
		Category:     "vision",
		Description:  "Idempotent backfill of historical content.media rows missing blob_id into content.media_blobs (SHA-256)",
		MinRegime:    scheduler_models.RegimeModerate,
		LockScope:    scheduler_models.LockScopeGlobalSQL,
		MinInterval:  15 * time.Minute,
		MaxStaleness: 24 * time.Hour,
		Fn:           runVisionComputeSHA256,
	})

	// 2. media.compute_pdq : calcul permanent des empreintes perceptuelles PDQ + backlog historique
	eng.Register(JobDefinition{
		Name:         "media.compute_pdq",
		Category:     "vision",
		Description:  "Adaptive PDQ perceptual hash indexing of active media_blobs via isolated vision worker with quarantine on repeated failures",
		MinRegime:    scheduler_models.RegimeModerate,
		LockScope:    scheduler_models.LockScopeGlobalSQL,
		MinInterval:  10 * time.Minute,
		MaxStaleness: 24 * time.Hour,
		Fn:           runVisionComputePDQ,
	})

	// 3. media.extract_orb : extraction ORB adaptative via le worker C++ isolé (Faiss/NVMe)
	eng.Register(JobDefinition{
		Name:         "media.extract_orb",
		Category:     "vision",
		Description:  "Adaptive OpenCV ORB keypoint extraction and NVMe binary index ingestion via isolated C++ vision worker",
		MinRegime:    scheduler_models.RegimeIdle,
		LockScope:    scheduler_models.LockScopeGlobalSQL,
		MinInterval:  15 * time.Minute,
		MaxStaleness: 24 * time.Hour,
		Fn:           runVisionExtractORB,
	})

	// 4. media.rebuild_visual_index : compaction / reconstruction complète de l'index Faiss NVMe (fenêtre creuse ou déclenchement admin)
	eng.Register(JobDefinition{
		Name:         "media.rebuild_visual_index",
		Category:     "vision",
		Description:  "Off-peak compaction and full reconstruction of the NVMe binary ORB/Faiss index from S3 descriptor archives or originals",
		MinRegime:    scheduler_models.RegimeDeepIdle,
		LockScope:    scheduler_models.LockScopeGlobalSQL,
		MinInterval:  24 * time.Hour,
		MaxStaleness: 7 * 24 * time.Hour,
		Fn:           runVisionRebuildVisualIndex,
	})

	// 5. media.verify_blob_integrity : contrôle périodique S3 <-> sha256 et cohérence content.media_blobs
	eng.Register(JobDefinition{
		Name:         "media.verify_blob_integrity",
		Category:     "vision",
		Description:  "Periodic off-peak S3 <-> SHA-256 and byte-size integrity audit of active content.media_blobs",
		MinRegime:    scheduler_models.RegimeDeepIdle,
		LockScope:    scheduler_models.LockScopeGlobalSQL,
		MinInterval:  24 * time.Hour,
		MaxStaleness: 72 * time.Hour,
		Fn:           runVisionVerifyBlobIntegrity,
	})
}

func runVisionComputeSHA256(ctx context.Context, cp scheduler_models.JobCheckpoint, trickle bool) (scheduler_models.JobCheckpoint, bool, error) {
	batchSize := variables.VisionBackfillBatchSize
	if batchSize <= 0 {
		batchSize = 100
	}
	if trickle {
		batchSize = max(batchSize/4, 10)
	}

	const maxChunksPerRun = 5
	for chunk := 0; chunk < maxChunksPerRun; chunk++ {
		if ctx.Err() != nil {
			return cp, false, ctx.Err()
		}
		stats, err := vision_service.BackfillLegacyMediaSHA256Batch(ctx, cp.LastID, batchSize)
		cp.LastID = stats.LastID
		cp.ItemsDone += int64(stats.Linked)
		cp.ItemsTotal += int64(stats.Scanned)
		if err != nil {
			return cp, false, err
		}
		if stats.Exhausted {
			cp.LastID = 0
			break
		}
		if errPause := pauseIfTrickle(ctx, trickle); errPause != nil {
			return cp, false, errPause
		}
	}

	if _, errDebt := vision_service.RefreshVisionIndexingDebt(ctx); errDebt != nil {
		numan_log.Warn(ctx).Err(errDebt).Job("media.compute_sha256").Dep(numan_log.DepPostgres).Msg("vision_debt_refresh_failed")
	}
	return cp, true, nil
}

func runVisionComputePDQ(ctx context.Context, cp scheduler_models.JobCheckpoint, trickle bool) (scheduler_models.JobCheckpoint, bool, error) {
	batchSize := variables.VisionPDQBatchSize
	if batchSize <= 0 {
		batchSize = 100
	}
	if trickle {
		batchSize = max(batchSize/4, 10)
	}

	const maxChunksPerRun = 5
	for chunk := 0; chunk < maxChunksPerRun; chunk++ {
		if ctx.Err() != nil {
			return cp, false, ctx.Err()
		}
		stats, err := vision_service.ComputePDQBatch(ctx, cp.LastID, batchSize)
		cp.LastID = stats.LastBlobID
		cp.ItemsDone += int64(stats.Indexed)
		cp.ItemsTotal += int64(stats.Scanned)
		if err != nil {
			return cp, false, err
		}
		if stats.Exhausted {
			cp.LastID = 0
			break
		}
		if errPause := pauseIfTrickle(ctx, trickle); errPause != nil {
			return cp, false, errPause
		}
	}

	if _, errDebt := vision_service.RefreshVisionIndexingDebt(ctx); errDebt != nil {
		numan_log.Warn(ctx).Err(errDebt).Job("media.compute_pdq").Dep(numan_log.DepPostgres).Msg("vision_debt_refresh_failed")
	}
	return cp, true, nil
}

func runVisionExtractORB(ctx context.Context, cp scheduler_models.JobCheckpoint, trickle bool) (scheduler_models.JobCheckpoint, bool, error) {
	batchSize := variables.VisionORBBatchSize
	if batchSize <= 0 {
		batchSize = 50
	}
	if trickle {
		batchSize = max(batchSize/5, 5)
	}

	const maxChunksPerRun = 4
	for chunk := 0; chunk < maxChunksPerRun; chunk++ {
		if ctx.Err() != nil {
			return cp, false, ctx.Err()
		}
		stats, err := vision_service.ExtractORBBatch(ctx, cp.LastID, batchSize)
		cp.LastID = stats.LastBlobID
		cp.ItemsDone += int64(stats.Indexed)
		cp.ItemsTotal += int64(stats.Scanned)
		if err != nil {
			return cp, false, err
		}
		if stats.Exhausted {
			cp.LastID = 0
			break
		}
		if errPause := pauseIfTrickle(ctx, trickle); errPause != nil {
			return cp, false, errPause
		}
	}

	if _, errDebt := vision_service.RefreshVisionIndexingDebt(ctx); errDebt != nil {
		numan_log.Warn(ctx).Err(errDebt).Job("media.extract_orb").Dep(numan_log.DepPostgres).Msg("vision_debt_refresh_failed")
	}
	return cp, true, nil
}

func runVisionRebuildVisualIndex(ctx context.Context, cp scheduler_models.JobCheckpoint, trickle bool) (scheduler_models.JobCheckpoint, bool, error) {
	batchSize := variables.VisionRebuildBatchSize
	if batchSize <= 0 {
		batchSize = 200
	}
	if trickle {
		batchSize = max(batchSize/4, 25)
	}

	const maxChunksPerRun = 10
	for chunk := 0; chunk < maxChunksPerRun; chunk++ {
		if ctx.Err() != nil {
			return cp, false, ctx.Err()
		}
		stats, err := vision_service.RebuildVisualIndexBatch(ctx, cp.LastID, batchSize)
		cp.LastID = stats.LastBlobID
		cp.ItemsDone += int64(stats.IndexedBlobs)
		cp.ItemsTotal += int64(stats.Scanned)
		if err != nil {
			return cp, false, err
		}
		if stats.Exhausted {
			cp.LastID = 0
			break
		}
		if errPause := pauseIfTrickle(ctx, trickle); errPause != nil {
			return cp, false, errPause
		}
	}

	return cp, true, nil
}

func runVisionVerifyBlobIntegrity(ctx context.Context, cp scheduler_models.JobCheckpoint, trickle bool) (scheduler_models.JobCheckpoint, bool, error) {
	batchSize := variables.VisionIntegrityBatchSize
	if batchSize <= 0 {
		batchSize = 100
	}
	if trickle {
		batchSize = max(batchSize/4, 10)
	}

	const maxChunksPerRun = 5
	for chunk := 0; chunk < maxChunksPerRun; chunk++ {
		if ctx.Err() != nil {
			return cp, false, ctx.Err()
		}
		stats, err := vision_service.VerifyBlobIntegrityBatch(ctx, cp.LastID, batchSize)
		cp.LastID = stats.LastBlobID
		cp.ItemsDone += int64(stats.Verified)
		cp.ItemsTotal += int64(stats.Verified + stats.Mismatches + stats.Errors)
		if err != nil {
			return cp, false, err
		}
		if stats.Exhausted {
			cp.LastID = 0
			break
		}
		if errPause := pauseIfTrickle(ctx, trickle); errPause != nil {
			return cp, false, errPause
		}
	}

	return cp, true, nil
}
