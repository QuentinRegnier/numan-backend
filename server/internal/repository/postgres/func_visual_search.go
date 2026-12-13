package postgres

import (
	"context"
	"database/sql"
	"net/http"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/vision_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	pgInfra "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/postgres"
	"github.com/lib/pq"
)

// FuncCreateVisualSearchSession persiste une session de recherche visuelle administrateur en L3 PostgreSQL.
func FuncCreateVisualSearchSession(ctx context.Context, sess vision_models.VisualSearchSession) error {
	if pgInfra.WriteDB() == nil {
		return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Le service de base de données est momentanément indisponible.", numan_error.New("PostgreSQL DB not initialized"))
	}
	const query = `SELECT moderation.func_create_visual_search_session($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)`
	_, err := pgInfra.WriteDB().ExecContext(
		ctx, query,
		sess.SearchID,
		sess.AdminUserID,
		sess.SourceMediaID,
		sess.SourceBlobID,
		sess.SourceStoragePath,
		sess.SourceSHA256,
		sess.SourcePDQHash,
		sess.SourceORBFeaturePath,
		sess.CurrentLimit,
		sess.CreatedAt,
		sess.ExpiresAt,
	)
	if err != nil {
		return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Impossible de créer la session de recherche visuelle.", err)
	}
	return nil
}

// FuncGetVisualSearchSession récupère une session de recherche visuelle par search_id.
func FuncGetVisualSearchSession(ctx context.Context, searchID int64) (vision_models.VisualSearchSession, error) {
	if pgInfra.ReadDB() == nil {
		return vision_models.VisualSearchSession{}, numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Le service de base de données est momentanément indisponible.", numan_error.New("PostgreSQL DB not initialized"))
	}
	const query = `SELECT search_id, admin_user_id, source_media_id, source_blob_id, source_storage_path, source_sha256, source_pdq_hash, source_orb_feature_path, current_limit, status, created_at, updated_at, expires_at FROM moderation.func_get_visual_search_session($1)`
	var sess vision_models.VisualSearchSession
	err := pgInfra.ReadDB().QueryRowContext(ctx, query, searchID).Scan(
		&sess.SearchID,
		&sess.AdminUserID,
		&sess.SourceMediaID,
		&sess.SourceBlobID,
		&sess.SourceStoragePath,
		&sess.SourceSHA256,
		&sess.SourcePDQHash,
		&sess.SourceORBFeaturePath,
		&sess.CurrentLimit,
		&sess.Status,
		&sess.CreatedAt,
		&sess.UpdatedAt,
		&sess.ExpiresAt,
	)
	if err != nil {
		if numan_error.Is(err, sql.ErrNoRows) {
			return vision_models.VisualSearchSession{}, numan_error.NewNotFound(numan_error.CodeNotFound, "Session de recherche visuelle introuvable.", err)
		}
		return vision_models.VisualSearchSession{}, numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Impossible de récupérer la session de recherche visuelle.", err)
	}
	return sess, nil
}

// FuncUpdateVisualSearchSessionLimit met à jour la limite courante lors d'un /expand.
func FuncUpdateVisualSearchSessionLimit(ctx context.Context, searchID int64, newLimit int, nowMs int64) error {
	if pgInfra.WriteDB() == nil {
		return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Le service de base de données est momentanément indisponible.", numan_error.New("PostgreSQL DB not initialized"))
	}
	const query = `SELECT moderation.func_update_visual_search_session_limit($1, $2, $3)`
	if _, err := pgInfra.WriteDB().ExecContext(ctx, query, searchID, newLimit, nowMs); err != nil {
		return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Impossible de mettre à jour la session de recherche visuelle.", err)
	}
	return nil
}

// FuncListVisualIndexPDQCandidates retourne un lot keyset d'empreintes PDQ indexées pour filtrage Hamming.
func FuncListVisualIndexPDQCandidates(ctx context.Context, afterBlobID int64, limit int) ([]vision_models.PDQIndexRow, error) {
	if pgInfra.ReadDB() == nil {
		return nil, numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Le service de base de données est momentanément indisponible.", numan_error.New("PostgreSQL DB not initialized"))
	}
	if limit <= 0 {
		limit = 1000
	}
	const query = `SELECT blob_id, sha256, pdq_hash, pdq_quality, orb_feature_path, orb_keypoints_count FROM content.func_list_visual_index_pdq_candidates($1, $2)`
	rows, err := pgInfra.ReadDB().QueryContext(ctx, query, afterBlobID, limit)
	if err != nil {
		return nil, numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Impossible de lister les empreintes PDQ candidates.", err)
	}
	defer func() {
		if errClose := rows.Close(); errClose != nil {
			numan_log.Warn(ctx).Dep(numan_log.DepPostgres).Operation("func_list_visual_index_pdq_candidates").Err(errClose).Msg("postgres_rows_close_failed")
		}
	}()

	items := make([]vision_models.PDQIndexRow, 0)
	for rows.Next() {
		var it vision_models.PDQIndexRow
		if errScan := rows.Scan(&it.BlobID, &it.SHA256, &it.PDQHash, &it.PDQQuality, &it.ORBFeaturePath, &it.ORBKeypointsCount); errScan != nil {
			return nil, numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Impossible de lire une empreinte PDQ candidate.", errScan)
		}
		items = append(items, it)
	}
	if errRows := rows.Err(); errRows != nil {
		return nil, numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Erreur d'itération sur les empreintes PDQ.", errRows)
	}
	return items, nil
}

// FuncFindMediaOccurrencesByBlobIDs retourne toutes les occurrences content.media associées aux blob_ids
// (incluant soft-deleted -1, rejetés -2 et quarantaine 2) avec leurs posts et conversations associés.
func FuncFindMediaOccurrencesByBlobIDs(ctx context.Context, blobIDs []int64) ([]vision_models.MediaOccurrenceRow, error) {
	if len(blobIDs) == 0 {
		return []vision_models.MediaOccurrenceRow{}, nil
	}
	if pgInfra.ReadDB() == nil {
		return nil, numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Le service de base de données est momentanément indisponible.", numan_error.New("PostgreSQL DB not initialized"))
	}
	const query = `SELECT media_id, blob_id, owner_id, storage_path, visibility, created_at, post_ids, conversation_ids FROM content.func_find_media_occurrences_by_blob_ids($1)`
	rows, err := pgInfra.ReadDB().QueryContext(ctx, query, pq.Array(blobIDs))
	if err != nil {
		return nil, numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Impossible de résoudre les occurrences médias associées aux blobs.", err)
	}
	defer func() {
		if errClose := rows.Close(); errClose != nil {
			numan_log.Warn(ctx).Dep(numan_log.DepPostgres).Operation("func_find_media_occurrences_by_blob_ids").Err(errClose).Msg("postgres_rows_close_failed")
		}
	}()

	items := make([]vision_models.MediaOccurrenceRow, 0)
	for rows.Next() {
		var it vision_models.MediaOccurrenceRow
		var postIDs pq.Int64Array
		var convIDs pq.Int64Array
		if errScan := rows.Scan(&it.MediaID, &it.BlobID, &it.OwnerID, &it.StoragePath, &it.Visibility, &it.CreatedAt, &postIDs, &convIDs); errScan != nil {
			return nil, numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Impossible de lire une occurrence média.", errScan)
		}
		it.PostIDs = []int64(postIDs)
		if it.PostIDs == nil {
			it.PostIDs = []int64{}
		}
		it.ConversationIDs = []int64(convIDs)
		if it.ConversationIDs == nil {
			it.ConversationIDs = []int64{}
		}
		items = append(items, it)
	}
	if errRows := rows.Err(); errRows != nil {
		return nil, numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Erreur d'itération sur les occurrences médias.", errRows)
	}
	return items, nil
}

// FuncBulkUpdateMediaVisibility applique une décision de modération groupée (quarantaine 2, rejet -2, soft-delete -1).
func FuncBulkUpdateMediaVisibility(ctx context.Context, mediaIDs []int64, newVisibility int16, nowMs int64) ([]vision_models.BulkModerationItemResult, error) {
	if len(mediaIDs) == 0 {
		return []vision_models.BulkModerationItemResult{}, nil
	}
	if pgInfra.WriteDB() == nil {
		return nil, numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Le service de base de données est momentanément indisponible.", numan_error.New("PostgreSQL DB not initialized"))
	}
	const query = `SELECT media_id, old_visibility, new_visibility FROM moderation.func_bulk_update_media_visibility($1, $2, $3)`
	rows, err := pgInfra.WriteDB().QueryContext(ctx, query, pq.Array(mediaIDs), newVisibility, nowMs)
	if err != nil {
		return nil, numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Impossible d'appliquer la modération groupée des médias.", err)
	}
	defer func() {
		if errClose := rows.Close(); errClose != nil {
			numan_log.Warn(ctx).Dep(numan_log.DepPostgres).Operation("func_bulk_update_media_visibility").Err(errClose).Msg("postgres_rows_close_failed")
		}
	}()

	results := make([]vision_models.BulkModerationItemResult, 0, len(mediaIDs))
	for rows.Next() {
		var r vision_models.BulkModerationItemResult
		if errScan := rows.Scan(&r.MediaID, &r.OldVisibility, &r.NewVisibility); errScan != nil {
			return nil, numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Impossible de lire le résultat de modération groupée.", errScan)
		}
		results = append(results, r)
	}
	if errRows := rows.Err(); errRows != nil {
		return nil, numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeDatabaseError, "Erreur d'itération sur les résultats de modération groupée.", errRows)
	}
	return results, nil
}
