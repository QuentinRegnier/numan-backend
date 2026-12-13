package postgres

import (
	"context"
	"net/http"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/postgres"
	"github.com/lib/pq"
)

// ClaimedMediaItem représente un média revendiqué en Phase 1 (bail L3) pour destruction physique S3 ou découplage blob.
type ClaimedMediaItem struct {
	ID          int64
	BlobID      int64
	StoragePath string
}

// FuncClaimMediaForHardDelete exécute la Phase 1 du protocole 2-phase anti-orphelins S3 :
// pose un bail (visibility = -3, purge_claimed_at = nowMs) sur les médias éligibles selon
// les cutoffs dynamiques fournis par Go et retourne leurs (id, storage_path) sans encore supprimer
// les lignes SQL.
func FuncClaimMediaForHardDelete(
	ctx context.Context,
	nowMs int64,
	softDelCutoffMs int64,
	rejectedCutoffMs int64,
	pendingCutoffMs int64,
	articlePendingCutoffMs int64,
	leaseCutoffMs int64,
	limit int,
) ([]ClaimedMediaItem, error) {
	if postgres.WriteDB() == nil {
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

	query := `SELECT id, blob_id, storage_path FROM content.func_claim_media_for_hard_delete($1, $2, $3, $4, $5, $6, $7)`
	rows, err := postgres.WriteDB().QueryContext(
		ctx,
		query,
		nowMs,
		softDelCutoffMs,
		rejectedCutoffMs,
		pendingCutoffMs,
		articlePendingCutoffMs,
		leaseCutoffMs,
		limit,
	)
	if err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de revendiquer les médias éligibles à la purge 2-phase.",
			err,
		)
	}
	defer func() {
		if errClose := rows.Close(); errClose != nil {
			numan_log.Warn(ctx).Dep(numan_log.DepPostgres).Operation("func_claim_media_for_hard_delete").Err(errClose).Msg("postgres_rows_close_failed")
		}
	}()

	results := make([]ClaimedMediaItem, 0)
	for rows.Next() {
		var r ClaimedMediaItem
		if errScan := rows.Scan(&r.ID, &r.BlobID, &r.StoragePath); errScan != nil {
			return nil, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Impossible de lire un média revendiqué pour purge.",
				errScan,
			)
		}
		results = append(results, r)
	}

	if errRows := rows.Err(); errRows != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible d'itérer sur les médias revendiqués pour purge.",
			errRows,
		)
	}

	return results, nil
}

// FuncConfirmMediaHardDelete exécute la Phase 2 du protocole 2-phase anti-orphelins S3 :
// supprime physiquement de content.media UNIQUEMENT les IDs dont la suppression sur MinIO a été confirmée.
func FuncConfirmMediaHardDelete(ctx context.Context, ids []int64) (int64, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	if postgres.WriteDB() == nil {
		return 0, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Le service de base de données est momentanément indisponible.",
			numan_error.New("PostgreSQL connection 'PostgresDB' is not initialized"),
		)
	}

	var deleted int64
	query := `SELECT content.func_confirm_media_hard_delete($1)`
	if err := postgres.WriteDB().QueryRowContext(ctx, query, pq.Array(ids)).Scan(&deleted); err != nil {
		return 0, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de confirmer la suppression définitive des médias en PostgreSQL.",
			err,
		)
	}

	return deleted, nil
}
