package postgres

import (
	"context"
	"net/http"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	pgInfra "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/postgres"
	"github.com/lib/pq"
)

// MarkedMediaBlobGCItem représente un blob physique marqué candidat à suppression
// (grace_until) pour éviction L1 immédiate.
type MarkedMediaBlobGCItem struct {
	ID     int64
	SHA256 string
}

// ClaimedMediaBlobItem représente un blob physique revendiqué en Phase 2 du GC
// (bail purge_claimed_at) avant suppression S3.
type ClaimedMediaBlobItem struct {
	ID          int64
	SHA256      string
	StoragePath string
}

// FuncMarkUnreferencedMediaBlobsForGC identifie les content.media_blobs actifs sans aucune référence réelle
// (NOT EXISTS dans content.media, moderation.legal_holds, compliance.moderation_archive) et pose grace_until.
func FuncMarkUnreferencedMediaBlobsForGC(
	ctx context.Context,
	nowMs, graceUntilMs int64,
	limit int,
) ([]MarkedMediaBlobGCItem, error) {
	if pgInfra.WriteDB() == nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Le service de base de données est momentanément indisponible.",
			numan_error.New("PostgreSQL connection 'PostgresDB' is not initialized"),
		)
	}
	if limit <= 0 {
		limit = 200
	}

	const query = `SELECT id, sha256 FROM content.func_mark_unreferenced_media_blobs_for_gc($1, $2, $3)`
	rows, err := pgInfra.WriteDB().QueryContext(ctx, query, nowMs, graceUntilMs, limit)
	if err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de marquer les blobs média orphelins pour la période de grâce.",
			err,
		)
	}
	defer func() {
		if errClose := rows.Close(); errClose != nil {
			numan_log.Warn(ctx).
				Dep(numan_log.DepPostgres).
				Operation("func_mark_unreferenced_media_blobs_for_gc").
				Err(errClose).
				Msg("postgres_rows_close_failed")
		}
	}()

	results := make([]MarkedMediaBlobGCItem, 0)
	for rows.Next() {
		var item MarkedMediaBlobGCItem
		if errScan := rows.Scan(&item.ID, &item.SHA256); errScan != nil {
			return nil, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Impossible de lire un blob média marqué pour purge.",
				errScan,
			)
		}
		results = append(results, item)
	}
	if errRows := rows.Err(); errRows != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible d'itérer sur les blobs média marqués pour purge.",
			errRows,
		)
	}
	return results, nil
}

// FuncClaimMediaBlobsForHardDelete acquiert le bail 2-phase (storage_status = 3, purge_claimed_at = nowMs)
// sur les blobs dont la période de grâce (ou le bail précédent) a expiré après seconde vérification SQL.
func FuncClaimMediaBlobsForHardDelete(
	ctx context.Context,
	nowMs, leaseCutoffMs int64,
	limit int,
) ([]ClaimedMediaBlobItem, error) {
	if pgInfra.WriteDB() == nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Le service de base de données est momentanément indisponible.",
			numan_error.New("PostgreSQL connection 'PostgresDB' is not initialized"),
		)
	}
	if limit <= 0 {
		limit = 200
	}

	const query = `SELECT id, sha256, storage_path FROM content.func_claim_media_blobs_for_hard_delete($1, $2, $3)`
	rows, err := pgInfra.WriteDB().QueryContext(ctx, query, nowMs, leaseCutoffMs, limit)
	if err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de revendiquer les blobs média éligibles à la purge S3.",
			err,
		)
	}
	defer func() {
		if errClose := rows.Close(); errClose != nil {
			numan_log.Warn(ctx).
				Dep(numan_log.DepPostgres).
				Operation("func_claim_media_blobs_for_hard_delete").
				Err(errClose).
				Msg("postgres_rows_close_failed")
		}
	}()

	results := make([]ClaimedMediaBlobItem, 0)
	for rows.Next() {
		var item ClaimedMediaBlobItem
		if errScan := rows.Scan(&item.ID, &item.SHA256, &item.StoragePath); errScan != nil {
			return nil, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Impossible de lire un blob média revendiqué pour purge S3.",
				errScan,
			)
		}
		results = append(results, item)
	}
	if errRows := rows.Err(); errRows != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible d'itérer sur les blobs média revendiqués pour purge S3.",
			errRows,
		)
	}
	return results, nil
}

// FuncConfirmMediaBlobHardDelete supprime définitivement de content.media_blobs UNIQUEMENT les blobs
// dont la suppression physique sur S3/MinIO a été confirmée.
func FuncConfirmMediaBlobHardDelete(ctx context.Context, ids []int64) (int64, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	if pgInfra.WriteDB() == nil {
		return 0, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Le service de base de données est momentanément indisponible.",
			numan_error.New("PostgreSQL connection 'PostgresDB' is not initialized"),
		)
	}

	var deleted int64
	const query = `SELECT content.func_confirm_media_blob_hard_delete($1)`
	if err := pgInfra.WriteDB().QueryRowContext(ctx, query, pq.Array(ids)).Scan(&deleted); err != nil {
		return 0, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de confirmer la suppression définitive des blobs média en PostgreSQL.",
			err,
		)
	}
	return deleted, nil
}
