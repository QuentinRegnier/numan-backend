package postgres

import (
	"context"
	"database/sql"
	"net/http"
	"strings"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/vision_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	pgInfra "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/postgres"
)

// FuncListLegacyMediaWithoutBlob retourne un lot borné de médias historiques actifs sans blob_id (rattrapage SHA-256).
func FuncListLegacyMediaWithoutBlob(ctx context.Context, afterID int64, limit int) ([]vision_models.LegacyMediaBackfillItem, error) {
	if pgInfra.ReadDB() == nil {
		return nil, numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Le service de base de données est momentanément indisponible.", numan_error.New("PostgreSQL DB not initialized"))
	}
	if limit <= 0 {
		limit = 100
	}
	const query = `SELECT id, owner_id, storage_path, visibility, created_at FROM content.func_list_legacy_media_without_blob($1, $2)`
	rows, err := pgInfra.ReadDB().QueryContext(ctx, query, afterID, limit)
	if err != nil {
		return nil, numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Impossible de lister les médias historiques sans blob_id.", err)
	}
	defer func() {
		if errClose := rows.Close(); errClose != nil {
			numan_log.Warn(ctx).Dep(numan_log.DepPostgres).Operation("func_list_legacy_media_without_blob").Err(errClose).Msg("postgres_rows_close_failed")
		}
	}()

	items := make([]vision_models.LegacyMediaBackfillItem, 0)
	for rows.Next() {
		var it vision_models.LegacyMediaBackfillItem
		if errScan := rows.Scan(&it.ID, &it.OwnerID, &it.StoragePath, &it.Visibility, &it.CreatedAt); errScan != nil {
			return nil, numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Impossible de lire un média historique pour backfill SHA-256.", errScan)
		}
		items = append(items, it)
	}
	if errRows := rows.Err(); errRows != nil {
		return nil, numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Erreur d'itération sur les médias historiques.", errRows)
	}
	return items, nil
}

// FuncLinkMediaToBlob rattache de manière idempotente un média historique (blob_id IS NULL) à son blob physique canonique.
func FuncLinkMediaToBlob(ctx context.Context, mediaID, blobID int64, storagePath string, nowMs int64) (bool, error) {
	if pgInfra.WriteDB() == nil {
		return false, numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Le service de base de données est momentanément indisponible.", numan_error.New("PostgreSQL DB not initialized"))
	}
	var updated bool
	const query = `SELECT content.func_link_media_to_blob($1, $2, $3, $4)`
	if err := pgInfra.WriteDB().QueryRowContext(ctx, query, mediaID, blobID, storagePath, nowMs).Scan(&updated); err != nil {
		return false, numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Impossible de rattacher le média historique au blob.", err)
	}
	return updated, nil
}

// FuncListBlobsPendingPDQ retourne un lot borné de blobs actifs sans empreinte PDQ (hors quarantaine).
func FuncListBlobsPendingPDQ(ctx context.Context, afterBlobID int64, maxRetries int16, limit int) ([]vision_models.PendingPDQBlobItem, error) {
	if pgInfra.ReadDB() == nil {
		return nil, numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Le service de base de données est momentanément indisponible.", numan_error.New("PostgreSQL DB not initialized"))
	}
	if limit <= 0 {
		limit = 100
	}
	if maxRetries <= 0 {
		maxRetries = 5
	}
	const query = `SELECT blob_id, sha256, storage_path, format, retry_count, created_at FROM content.func_list_blobs_pending_pdq($1, $2, $3)`
	rows, err := pgInfra.ReadDB().QueryContext(ctx, query, afterBlobID, maxRetries, limit)
	if err != nil {
		return nil, numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Impossible de lister les blobs en attente d'indexation PDQ.", err)
	}
	defer func() {
		if errClose := rows.Close(); errClose != nil {
			numan_log.Warn(ctx).Dep(numan_log.DepPostgres).Operation("func_list_blobs_pending_pdq").Err(errClose).Msg("postgres_rows_close_failed")
		}
	}()

	items := make([]vision_models.PendingPDQBlobItem, 0)
	for rows.Next() {
		var it vision_models.PendingPDQBlobItem
		if errScan := rows.Scan(&it.BlobID, &it.SHA256, &it.StoragePath, &it.Format, &it.RetryCount, &it.CreatedAt); errScan != nil {
			return nil, numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Impossible de lire un blob en attente PDQ.", errScan)
		}
		items = append(items, it)
	}
	if errRows := rows.Err(); errRows != nil {
		return nil, numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Erreur d'itération sur les blobs en attente PDQ.", errRows)
	}
	return items, nil
}

// FuncGetMediaVisualIndexByBlob récupère l'entrée content.media_visual_index d'un blob physique.
func FuncGetMediaVisualIndexByBlob(ctx context.Context, blobID int64) (vision_models.MediaVisualIndexPayload, error) {
	if pgInfra.ReadDB() == nil {
		return vision_models.MediaVisualIndexPayload{}, numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Le service de base de données est momentanément indisponible.", numan_error.New("PostgreSQL DB not initialized"))
	}
	const query = `SELECT blob_id, sha256, pdq_hash, pdq_quality, algo_version, index_status, orb_keypoints_count, orb_feature_path, retry_count, last_error, indexed_at, updated_at FROM content.func_get_media_visual_index_by_blob($1)`
	var v vision_models.MediaVisualIndexPayload
	err := pgInfra.ReadDB().QueryRowContext(ctx, query, blobID).Scan(
		&v.BlobID,
		&v.SHA256,
		&v.PDQHash,
		&v.PDQQuality,
		&v.AlgoVersion,
		&v.IndexStatus,
		&v.ORBKeypointsCount,
		&v.ORBFeaturePath,
		&v.RetryCount,
		&v.LastError,
		&v.IndexedAt,
		&v.UpdatedAt,
	)
	if err != nil {
		if numan_error.Is(err, sql.ErrNoRows) {
			return vision_models.MediaVisualIndexPayload{}, numan_error.NewNotFound(numan_error.CodeNotFound, "Index visuel introuvable pour ce blob.", err)
		}
		return vision_models.MediaVisualIndexPayload{}, numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Impossible de récupérer l'index visuel du blob.", err)
	}
	return v, nil
}

// FuncUpsertMediaVisualIndexPDQ enregistre de manière idempotente l'empreinte PDQ 256 bits d'un blob.
func FuncUpsertMediaVisualIndexPDQ(ctx context.Context, blobID int64, sha256Hex string, pdqHash []byte, pdqQuality int16, algoVersion string, nowMs int64) error {
	if pgInfra.WriteDB() == nil {
		return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Le service de base de données est momentanément indisponible.", numan_error.New("PostgreSQL DB not initialized"))
	}
	if len(pdqHash) != 32 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'empreinte PDQ doit contenir exactement 32 octets.", nil)
	}
	const query = `SELECT content.func_upsert_media_visual_index_pdq($1, $2, $3, $4, $5, $6)`
	if _, err := pgInfra.WriteDB().ExecContext(ctx, query, blobID, strings.ToLower(strings.TrimSpace(sha256Hex)), pdqHash, pdqQuality, algoVersion, nowMs); err != nil {
		return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Impossible d'enregistrer l'empreinte PDQ du blob.", err)
	}
	return nil
}

// FuncRecordMediaVisualIndexFailure incrémente retry_count et bascule le blob en quarantined (3) dès que maxRetries est atteint.
func FuncRecordMediaVisualIndexFailure(ctx context.Context, blobID int64, sha256Hex, algoVersion, errMsg string, maxRetries int16, nowMs int64) (int16, error) {
	if pgInfra.WriteDB() == nil {
		return 0, numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Le service de base de données est momentanément indisponible.", numan_error.New("PostgreSQL DB not initialized"))
	}
	var newStatus int16
	const query = `SELECT content.func_record_media_visual_index_failure($1, $2, $3, $4, $5, $6)`
	if err := pgInfra.WriteDB().QueryRowContext(ctx, query, blobID, strings.ToLower(strings.TrimSpace(sha256Hex)), algoVersion, errMsg, maxRetries, nowMs).Scan(&newStatus); err != nil {
		return 0, numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Impossible d'enregistrer l'échec d'indexation visuelle.", err)
	}
	return newStatus, nil
}

// FuncListActiveBlobsForIntegrity retourne un lot keyset de blobs actifs à vérifier contre S3.
func FuncListActiveBlobsForIntegrity(ctx context.Context, afterBlobID int64, limit int) ([]vision_models.BlobIntegrityItem, error) {
	if pgInfra.ReadDB() == nil {
		return nil, numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Le service de base de données est momentanément indisponible.", numan_error.New("PostgreSQL DB not initialized"))
	}
	if limit <= 0 {
		limit = 100
	}
	const query = `SELECT id, sha256, storage_path, size_bytes FROM content.func_list_active_blobs_for_integrity($1, $2)`
	rows, err := pgInfra.ReadDB().QueryContext(ctx, query, afterBlobID, limit)
	if err != nil {
		return nil, numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Impossible de lister les blobs pour contrôle d'intégrité.", err)
	}
	defer func() {
		if errClose := rows.Close(); errClose != nil {
			numan_log.Warn(ctx).Dep(numan_log.DepPostgres).Operation("func_list_active_blobs_for_integrity").Err(errClose).Msg("postgres_rows_close_failed")
		}
	}()

	items := make([]vision_models.BlobIntegrityItem, 0)
	for rows.Next() {
		var it vision_models.BlobIntegrityItem
		if errScan := rows.Scan(&it.ID, &it.SHA256, &it.StoragePath, &it.SizeBytes); errScan != nil {
			return nil, numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Impossible de lire un blob pour contrôle d'intégrité.", errScan)
		}
		items = append(items, it)
	}
	if errRows := rows.Err(); errRows != nil {
		return nil, numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Erreur d'itération sur les blobs d'intégrité.", errRows)
	}
	return items, nil
}

// FuncGetVisionIndexingDebt mesure la dette d'indexation séparément par famille (sha256, pdq, orb) :
// nombre de tâches en attente et âge maximal du backlog en millisecondes.
func FuncGetVisionIndexingDebt(ctx context.Context, nowMs int64) (vision_models.VisionIndexingDebtSnapshot, error) {
	if pgInfra.ReadDB() == nil {
		return vision_models.VisionIndexingDebtSnapshot{}, numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Le service de base de données est momentanément indisponible.", numan_error.New("PostgreSQL DB not initialized"))
	}
	const query = `SELECT sha256_backlog_count, sha256_oldest_age_ms, pdq_backlog_count, pdq_oldest_age_ms, orb_backlog_count, orb_oldest_age_ms, quarantined_count, indexed_pdq_count, indexed_orb_count FROM content.func_get_vision_indexing_debt($1)`
	snap := vision_models.VisionIndexingDebtSnapshot{ObservedAtMs: nowMs}
	err := pgInfra.ReadDB().QueryRowContext(ctx, query, nowMs).Scan(
		&snap.SHA256.BacklogCount,
		&snap.SHA256.OldestAgeMs,
		&snap.PDQ.BacklogCount,
		&snap.PDQ.OldestAgeMs,
		&snap.ORB.BacklogCount,
		&snap.ORB.OldestAgeMs,
		&snap.QuarantinedCount,
		&snap.IndexedPDQCount,
		&snap.IndexedORBCount,
	)
	if err != nil {
		return vision_models.VisionIndexingDebtSnapshot{}, numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Impossible de calculer la dette d'indexation visuelle.", err)
	}
	return snap, nil
}

// FuncListBlobsPendingORB retourne un lot borné de blobs actifs sans descripteurs ORB (hors quarantaine).
func FuncListBlobsPendingORB(ctx context.Context, afterBlobID int64, maxRetries int16, limit int) ([]vision_models.PendingORBBlobItem, error) {
	if pgInfra.ReadDB() == nil {
		return nil, numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Le service de base de données est momentanément indisponible.", numan_error.New("PostgreSQL DB not initialized"))
	}
	if limit <= 0 {
		limit = 50
	}
	if maxRetries <= 0 {
		maxRetries = 5
	}
	const query = `SELECT blob_id, sha256, storage_path, format, retry_count, created_at FROM content.func_list_blobs_pending_orb($1, $2, $3)`
	rows, err := pgInfra.ReadDB().QueryContext(ctx, query, afterBlobID, maxRetries, limit)
	if err != nil {
		return nil, numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Impossible de lister les blobs en attente d'extraction ORB.", err)
	}
	defer func() {
		if errClose := rows.Close(); errClose != nil {
			numan_log.Warn(ctx).Dep(numan_log.DepPostgres).Operation("func_list_blobs_pending_orb").Err(errClose).Msg("postgres_rows_close_failed")
		}
	}()

	items := make([]vision_models.PendingORBBlobItem, 0)
	for rows.Next() {
		var it vision_models.PendingORBBlobItem
		if errScan := rows.Scan(&it.BlobID, &it.SHA256, &it.StoragePath, &it.Format, &it.RetryCount, &it.CreatedAt); errScan != nil {
			return nil, numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Impossible de lire un blob en attente ORB.", errScan)
		}
		items = append(items, it)
	}
	if errRows := rows.Err(); errRows != nil {
		return nil, numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Erreur d'itération sur les blobs en attente ORB.", errRows)
	}
	return items, nil
}

// FuncUpsertMediaVisualIndexORB enregistre de manière idempotente les métadonnées ORB d'un blob (nb keypoints + chemin NVMe/S3).
func FuncUpsertMediaVisualIndexORB(ctx context.Context, blobID int64, sha256Hex string, keypointsCount int, featurePath, algoVersion string, nowMs int64) error {
	if pgInfra.WriteDB() == nil {
		return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Le service de base de données est momentanément indisponible.", numan_error.New("PostgreSQL DB not initialized"))
	}
	cleanPath := strings.TrimSpace(featurePath)
	if cleanPath == "" {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Le chemin des descripteurs ORB est obligatoire.", nil)
	}
	const query = `SELECT content.func_upsert_media_visual_index_orb($1, $2, $3, $4, $5, $6)`
	if _, err := pgInfra.WriteDB().ExecContext(ctx, query, blobID, strings.ToLower(strings.TrimSpace(sha256Hex)), keypointsCount, cleanPath, algoVersion, nowMs); err != nil {
		return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Impossible d'enregistrer les descripteurs ORB du blob.", err)
	}
	return nil
}

// FuncListBlobsForVisualIndexRebuild retourne un lot keyset de blobs actifs non quarantinés pour reconstruire l'index NVMe.
func FuncListBlobsForVisualIndexRebuild(ctx context.Context, afterBlobID int64, limit int) ([]vision_models.RebuildVisualIndexItem, error) {
	if pgInfra.ReadDB() == nil {
		return nil, numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Le service de base de données est momentanément indisponible.", numan_error.New("PostgreSQL DB not initialized"))
	}
	if limit <= 0 {
		limit = 200
	}
	const query = `SELECT blob_id, sha256, storage_path, orb_feature_path, orb_keypoints_count FROM content.func_list_blobs_for_visual_index_rebuild($1, $2)`
	rows, err := pgInfra.ReadDB().QueryContext(ctx, query, afterBlobID, limit)
	if err != nil {
		return nil, numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Impossible de lister les blobs pour reconstruction de l'index visuel.", err)
	}
	defer func() {
		if errClose := rows.Close(); errClose != nil {
			numan_log.Warn(ctx).Dep(numan_log.DepPostgres).Operation("func_list_blobs_for_visual_index_rebuild").Err(errClose).Msg("postgres_rows_close_failed")
		}
	}()

	items := make([]vision_models.RebuildVisualIndexItem, 0)
	for rows.Next() {
		var it vision_models.RebuildVisualIndexItem
		if errScan := rows.Scan(&it.BlobID, &it.SHA256, &it.StoragePath, &it.ORBFeaturePath, &it.ORBKeypointsCount); errScan != nil {
			return nil, numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Impossible de lire un blob pour reconstruction de l'index visuel.", errScan)
		}
		items = append(items, it)
	}
	if errRows := rows.Err(); errRows != nil {
		return nil, numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Erreur d'itération sur les blobs de reconstruction visuelle.", errRows)
	}
	return items, nil
}
