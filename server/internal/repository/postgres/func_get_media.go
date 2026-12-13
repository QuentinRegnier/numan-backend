package postgres

import (
	"context"
	"database/sql"
	"net/http"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/media_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/postgres"
)

func FuncGetMedia(ctx context.Context, mediaID int64) (media_models.MediaPayload, error) {
	if postgres.ReadDB() == nil {
		return media_models.MediaPayload{}, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Le service de base de données est momentanément indisponible.",
			numan_error.New("PostgreSQL connection 'PostgresDB' is not initialized"),
		)
	}

	query := `SELECT id, owner_id, blob_id, storage_path, visibility, created_at, updated_at FROM content.get_media($1)`

	var m media_models.MediaPayload
	err := postgres.ReadDB().QueryRowContext(ctx, query, mediaID).Scan(
		&m.ID,
		&m.OwnerID,
		&m.BlobID,
		&m.StoragePath,
		&m.Visibility,
		&m.CreatedAt,
		&m.UpdatedAt,
	)

	if err != nil {
		if numan_error.Is(err, sql.ErrNoRows) {
			return media_models.MediaPayload{}, numan_error.NewNotFound(
				numan_error.CodeNotFound,
				"Média introuvable.",
				numan_error.Errorf("media %d was not found in PostgreSQL (L3)", mediaID),
			)
		}
		return media_models.MediaPayload{}, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de récupérer le média.",
			err,
		)
	}

	// 🛑 Rejet si le média a été supprimé (Soft-Delete = -1) ou rejeté par la modération (-2)
	if m.Visibility == -1 {
		return m, numan_error.NewNotFound(
			numan_error.CodeNotFound,
			"Ce média a été supprimé.",
			numan_error.New("media is soft-deleted"),
		)
	}
	if m.Visibility == -2 {
		return m, numan_error.NewForbidden(
			numan_error.CodeMediaRejected,
			"Ce média a été retiré suite à une infraction aux règles de la communauté.",
			numan_error.New("media was rejected by moderation"),
		)
	}

	return m, nil
}
