package postgres

import (
	"context"
	"net/http"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/media_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/postgres"
	"github.com/lib/pq"
)

// FuncLoadMediaBatch charge en une seule requête PostgreSQL (ANY($1)) un lot de médias.
// Les filtres de visibilité (Soft-Delete / Rejet / Quarantaine) sont appliqués côté service
// afin de préserver exactement les codes d'erreur métier unitaires.
func FuncLoadMediaBatch(ctx context.Context, mediaIDs []int64) (map[int64]media_models.MediaPayload, error) {
	if len(mediaIDs) == 0 {
		return map[int64]media_models.MediaPayload{}, nil
	}
	if postgres.ReadDB() == nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Le service de base de données est momentanément indisponible.",
			numan_error.New("PostgreSQL connection 'PostgresDB' is not initialized"),
		)
	}

	query := `SELECT id, owner_id, blob_id, storage_path, visibility, ia_score, created_at, updated_at FROM content.func_load_media_batch($1)`
	rows, err := postgres.ReadDB().QueryContext(ctx, query, pq.Int64Array(mediaIDs))
	if err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de charger les médias en lot.",
			err,
		)
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil {
			numan_log.Warn(ctx).Dep(numan_log.DepPostgres).Operation("func_load_media_batch").Err(closeErr).Msg("postgres_rows_close_failed")
		}
	}()

	var out map[int64]media_models.MediaPayload
	for rows.Next() {
		var m media_models.MediaPayload
		if err := rows.Scan(&m.ID, &m.OwnerID, &m.BlobID, &m.StoragePath, &m.Visibility, &m.IAScore, &m.CreatedAt, &m.UpdatedAt); err != nil {
			return nil, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Impossible de scanner les données du média.",
				err,
			)
		}
		if out == nil {
			out = make(map[int64]media_models.MediaPayload, len(mediaIDs))
		}
		out[m.ID] = m
	}
	if err := rows.Err(); err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible d'itérer sur les médias.",
			err,
		)
	}
	if out == nil {
		return map[int64]media_models.MediaPayload{}, nil
	}
	return out, nil
}
