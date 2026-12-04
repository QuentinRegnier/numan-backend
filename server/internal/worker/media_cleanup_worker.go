package worker

import (
	"context"
	"strings"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg/metrics"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/mongo"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/media_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// ############################################################################
// # WORKER : MEDIA CLEANUP (PROTOCOLE 2-PHASE ANTI-ORPHELINS S3)
// ############################################################################

// processMediaCleanup orchestre la destruction physique sans fuite S3 possible :
//  1. Claim L3 (bail purge_claimed_at + visibility = -3 avec durées dynamiques)
//  2. RemovePhysicalMediaBatch sur MinIO Hot (RemoveObjects par lots de 1 000, protection maps/ et static/)
//  3. Confirm L3 (DELETE content.media) UNIQUEMENT pour les IDs confirmés supprimés sur MinIO
//  4. Éviction RAM L1 (Object Cache)
//  5. Purge Warm Storage L2 (MongoDB)
//
// En cas d'échec MinIO sur un objet, son ID n'est PAS confirmé en L3 ; à l'expiration du bail
// (variables.MediaHardDeleteLeaseDuration), il sera automatiquement repris au cycle suivant.
func processMediaCleanup(ctx context.Context) {
	nowMs := domain.TimeToMillis(domain.NowTime())

	softDelCutoffMs := variables.CutoffMillis(nowMs, variables.MediaSoftDeleteRetention)
	rejectedCutoffMs := variables.CutoffMillis(nowMs, variables.MediaRejectedRetention)
	pendingCutoffMs := variables.CutoffMillis(nowMs, variables.MediaPendingUploadRetention)
	articlePendingCutoffMs := variables.CutoffMillis(nowMs, variables.ArticlePendingMediaRetention)
	leaseCutoffMs := variables.CutoffMillis(nowMs, variables.MediaHardDeleteLeaseDuration)
	batchSize := variables.MediaHardDeleteBatchSize
	if batchSize <= 0 {
		batchSize = 200
	}

	// ── ÉTAPE 1 : CLAIM L3 (POSTGRESQL - BAIL 2-PHASE) ───────────────────────
	claimed, errClaim := postgres.FuncClaimMediaForHardDelete(
		ctx,
		nowMs,
		softDelCutoffMs,
		rejectedCutoffMs,
		pendingCutoffMs,
		articlePendingCutoffMs,
		leaseCutoffMs,
		batchSize,
	)
	if errClaim != nil {
		numan_log.Error(ctx).Err(errClaim).Msg("Garbage Collector Médias (2-Phase) : Échec critique du Claim Postgres (L3)")
		return
	}

	if len(claimed) == 0 {
		return
	}

	numan_log.Info(ctx).Int("claimed_count", len(claimed)).Msg("Garbage Collector Médias (2-Phase) : Médias revendiqués sous bail L3.")

	// ── ÉTAPE 2 : DESTRUCTION PHYSIQUE EN LOT SUR MINIO HOT (RemoveObjects) ──
	pathsToDelete := make([]string, 0, len(claimed))
	confirmedIDs := make([]int64, 0, len(claimed))
	itemsWithPath := make([]postgres.ClaimedMediaItem, 0, len(claimed))

	for _, item := range claimed {
		cleanPath := strings.TrimPrefix(strings.TrimSpace(item.StoragePath), "/")
		if cleanPath == "" {
			// Aucun objet S3 associé : éligible immédiatement à la confirmation SQL
			confirmedIDs = append(confirmedIDs, item.ID)
			continue
		}
		if media_service.IsProtectedStoragePath(cleanPath) {
			numan_log.Warn(ctx).
				Int64("media_id", item.ID).
				Str("storage_path", cleanPath).
				Msg("Garbage Collector Médias (2-Phase) : Chemin protégé ignoré (maps/ ou static/)")
			continue
		}
		pathsToDelete = append(pathsToDelete, cleanPath)
		itemsWithPath = append(itemsWithPath, postgres.ClaimedMediaItem{
			ID:          item.ID,
			StoragePath: cleanPath,
		})
	}

	var failedPaths map[string]error
	if len(pathsToDelete) > 0 {
		_, failedPaths = media_service.RemovePhysicalMediaBatch(ctx, pathsToDelete)
	}

	failedCount := 0
	for _, item := range itemsWithPath {
		if errObj, isFailed := failedPaths[item.StoragePath]; isFailed {
			failedCount++
			numan_log.Error(ctx).
				Err(errObj).
				Int64("media_id", item.ID).
				Str("storage_path", item.StoragePath).
				Msg("Garbage Collector Médias (2-Phase) : Échec S3 — ligne L3 conservée pour reprise après expiration du bail")
			continue
		}
		confirmedIDs = append(confirmedIDs, item.ID)
	}

	if len(confirmedIDs) == 0 {
		numan_log.Warn(ctx).Int("failed_s3_count", failedCount).Msg("Garbage Collector Médias (2-Phase) : Aucun média confirmé sur S3 ce cycle ; aucune suppression L3 exécutée.")
		return
	}

	// ── ÉTAPE 3 : CONFIRMATION L3 (DELETE content.media APRÈS PREUVE MINIO) ──
	deletedSQL, errConfirm := postgres.FuncConfirmMediaHardDelete(ctx, confirmedIDs)
	if errConfirm != nil {
		metrics.Default().RecordHardDelete("media", "l3", "error", uint64(len(confirmedIDs)))
		numan_log.Error(ctx).
			Err(errConfirm).
			Int("confirmed_ids", len(confirmedIDs)).
			Msg("Garbage Collector Médias (2-Phase) : Échec confirmation DELETE Postgres (L3)")
		return
	}
	if deletedSQL > 0 {
		metrics.Default().RecordHardDelete("media", "l3", "ok", uint64(deletedSQL))
	}

	// ── ÉTAPE 4 : ÉVICTION RAM L1 (OBJECT CACHE) ─────────────────────────────
	for _, id := range confirmedIDs {
		if errCache := object_cache_service.DeleteMediaFromObjectCache(ctx, id); errCache != nil {
			numan_log.Warn(ctx).
				Err(errCache).
				Str("worker", "media_cleanup").
				Int64("media_id", id).
				Msg("Garbage Collector Médias (2-Phase) : Échec éviction Object Cache (L1)")
		}
	}

	// ── ÉTAPE 5 : PURGE WARM STORAGE L2 (MONGODB) ────────────────────────────
	if errMongo := mongo.MongoDeleteMediaByIDs(confirmedIDs); errMongo != nil {
		metrics.Default().RecordHardDelete("media", "l2", "error", uint64(len(confirmedIDs)))
		numan_log.Error(ctx).Err(errMongo).Msg("Garbage Collector Médias (2-Phase) : Échec purge MongoDB (L2)")
	} else {
		metrics.Default().RecordHardDelete("media", "l2", "ok", uint64(len(confirmedIDs)))
	}

	numan_log.Info(ctx).
		Int("claimed", len(claimed)).
		Int("confirmed", len(confirmedIDs)).
		Int64("deleted_sql", deletedSQL).
		Int("failed_s3", failedCount).
		Msg("Garbage Collector Médias (2-Phase) : Cycle terminé (Claim L3 -> RemoveObjects S3 -> Confirm L3 -> L1 -> L2).")
}
