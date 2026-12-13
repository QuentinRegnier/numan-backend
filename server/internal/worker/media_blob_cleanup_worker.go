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
// # WORKER : MEDIA BLOB CLEANUP (GC 2-PHASE PHYSIQUE S3 DÉDIÉ)
// ############################################################################

// processMediaBlobCleanup exécute la destruction physique sécurisée des blobs orphelins :
//  1. Marque en période de grâce (`storage_status = 2`, `grace_until = now + MediaBlobGracePeriod`)
//     les `content.media_blobs` sans aucune référence réelle (`NOT EXISTS` dans `content.media`,
//     `moderation.legal_holds`, `compliance.moderation_archive`) et évince leur entrée L1.
//  2. À expiration de `grace_until` (ou d'un bail précédent expiré), acquiert le bail 2-phase
//     (`storage_status = 3`, `purge_claimed_at = now`) après une SECONDE vérification SQL de non-référence.
//  3. Supprime l'objet S3 via `media_service.RemovePhysicalMediaBatch` (protection `maps/` et `static/`).
//  4. Confirme la suppression L3 (`FuncConfirmMediaBlobHardDelete`) UNIQUEMENT pour les blobs confirmés supprimés sur S3.
//  5. Évince L1 (`MediaBlobs` + `MediaBlobBySHA256`) et purge L2 MongoDB (`content.media_blobs`).
func processMediaBlobCleanup(ctx context.Context) {
	nowMs := domain.TimeToMillis(domain.NowTime())
	graceMs := int64(0)
	if variables.MediaBlobGracePeriod > 0 {
		graceMs = variables.MediaBlobGracePeriod.Milliseconds()
	}
	graceUntilMs := nowMs + graceMs
	leaseCutoffMs := variables.CutoffMillis(nowMs, variables.MediaBlobHardDeleteLeaseDuration)
	batchSize := variables.MediaBlobHardDeleteBatchSize
	if batchSize <= 0 {
		batchSize = 200
	}

	// ── ÉTAPE 1 : MARQUAGE CANDIDATS (PÉRIODE DE GRÂCE) + ÉVICTION L1 ────────
	marked, errMark := postgres.FuncMarkUnreferencedMediaBlobsForGC(ctx, nowMs, graceUntilMs, batchSize)
	if errMark != nil {
		numan_log.Error(ctx).Err(errMark).Worker("media_blob_cleanup").Dep(numan_log.DepPostgres).Msg("media_blob_cleanup_mark_failed")
	} else if len(marked) > 0 {
		for _, item := range marked {
			if errEvict := object_cache_service.DeleteMediaBlobFromObjectCache(ctx, item.ID, item.SHA256); errEvict != nil {
				numan_log.Warn(ctx).Err(errEvict).Worker("media_blob_cleanup").Dep(numan_log.DepRedis).Int64("blob_id", item.ID).Msg("media_blob_cleanup_mark_l1_evict_failed")
			}
		}
		numan_log.Info(ctx).Worker("media_blob_cleanup").Dep(numan_log.DepPostgres).Count(len(marked)).Msg("media_blob_cleanup_marked_grace")
	}

	// ── ÉTAPE 2 : REVENDICATION BAIL 2-PHASE (APRÈS DOUBLE VÉRIFICATION SQL) ─
	claimed, errClaim := postgres.FuncClaimMediaBlobsForHardDelete(ctx, nowMs, leaseCutoffMs, batchSize)
	if errClaim != nil {
		numan_log.Error(ctx).Err(errClaim).Worker("media_blob_cleanup").Dep(numan_log.DepPostgres).Msg("media_blob_cleanup_claim_failed")
		return
	}
	if len(claimed) == 0 {
		return
	}

	numan_log.Info(ctx).Worker("media_blob_cleanup").Dep(numan_log.DepPostgres).Count(len(claimed)).Msg("media_blob_cleanup_claimed")

	// ── ÉTAPE 3 : DESTRUCTION PHYSIQUE S3 EN LOT (RemoveObjects) ─────────────
	pathsToDelete := make([]string, 0, len(claimed))
	confirmedItems := make([]postgres.ClaimedMediaBlobItem, 0, len(claimed))
	itemsWithPath := make([]postgres.ClaimedMediaBlobItem, 0, len(claimed))

	for _, item := range claimed {
		cleanPath := strings.TrimPrefix(strings.TrimSpace(item.StoragePath), "/")
		if cleanPath == "" {
			confirmedItems = append(confirmedItems, item)
			continue
		}
		if media_service.IsProtectedStoragePath(cleanPath) {
			numan_log.Warn(ctx).
				Worker("media_blob_cleanup").
				Int64("blob_id", item.ID).
				Str("storage_path", cleanPath).
				Msg("media_blob_cleanup_protected_path_skipped")
			continue
		}
		pathsToDelete = append(pathsToDelete, cleanPath)
		itemsWithPath = append(itemsWithPath, postgres.ClaimedMediaBlobItem{
			ID:          item.ID,
			SHA256:      item.SHA256,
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
				Worker("media_blob_cleanup").
				Dep(numan_log.DepMinIO).
				Int64("blob_id", item.ID).
				Str("storage_path", item.StoragePath).
				Msg("media_blob_cleanup_minio_delete_failed")
			continue
		}
		confirmedItems = append(confirmedItems, item)
	}

	if len(confirmedItems) == 0 {
		numan_log.Warn(ctx).Worker("media_blob_cleanup").Dep(numan_log.DepMinIO).Int("failed_s3_count", failedCount).Msg("media_blob_cleanup_no_confirmed_deletions")
		return
	}

	confirmedIDs := make([]int64, 0, len(confirmedItems))
	for _, item := range confirmedItems {
		confirmedIDs = append(confirmedIDs, item.ID)
	}

	// ── ÉTAPE 4 : CONFIRMATION L3 (DELETE content.media_blobs APRÈS S3) ──────
	deletedSQL, errConfirm := postgres.FuncConfirmMediaBlobHardDelete(ctx, confirmedIDs)
	if errConfirm != nil {
		metrics.Default().RecordHardDelete("media_blob", "l3", "error", uint64(len(confirmedIDs)))
		numan_log.Error(ctx).
			Err(errConfirm).
			Worker("media_blob_cleanup").
			Dep(numan_log.DepPostgres).
			Count(len(confirmedIDs)).
			Msg("media_blob_cleanup_postgres_confirm_failed")
		return
	}
	if deletedSQL > 0 {
		metrics.Default().RecordHardDelete("media_blob", "l3", "ok", uint64(deletedSQL))
	}

	// ── ÉTAPE 5 : ÉVICTION L1 & PURGE L2 MONGODB ─────────────────────────────
	for _, item := range confirmedItems {
		if errCache := object_cache_service.DeleteMediaBlobFromObjectCache(ctx, item.ID, item.SHA256); errCache != nil {
			numan_log.Warn(ctx).
				Err(errCache).
				Worker("media_blob_cleanup").
				Dep(numan_log.DepRedis).
				Int64("blob_id", item.ID).
				Msg("media_blob_cleanup_object_cache_evict_failed")
		}
	}

	if errMongo := mongo.MongoDeleteMediaBlobsByIDs(confirmedIDs); errMongo != nil {
		metrics.Default().RecordHardDelete("media_blob", "l2", "error", uint64(len(confirmedIDs)))
		numan_log.Error(ctx).Err(errMongo).Worker("media_blob_cleanup").Dep(numan_log.DepMongo).Count(len(confirmedIDs)).Msg("media_blob_cleanup_mongo_purge_failed")
	} else {
		metrics.Default().RecordHardDelete("media_blob", "l2", "ok", uint64(len(confirmedIDs)))
	}

	numan_log.Info(ctx).
		Worker("media_blob_cleanup").
		Int("marked", len(marked)).
		Int("claimed", len(claimed)).
		Int("confirmed", len(confirmedIDs)).
		Int64("deleted_sql", deletedSQL).
		Int("failed_s3", failedCount).
		Msg("media_blob_cleanup_cycle_completed")
}
