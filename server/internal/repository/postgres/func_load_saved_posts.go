package postgres

import (
	"context"
	"net/http"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/saved_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/postgres"
)

// FuncLoadSavedPostsKeyset charge les publications sauvegardées via content.func_load_saved_posts_keyset.
func FuncLoadSavedPostsKeyset(ctx context.Context, userID int64, beforeCreatedAt *int64, beforeID *int64, limit int64) ([]saved_models.SavedPayload, error) {
	if postgres.ReadDB() == nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Le service de base de données est momentanément indisponible.",
			numan_error.New("PostgreSQL connection 'PostgresDB' is not initialized"),
		)
	}

	query := `SELECT id, user_id, post_id, created_at FROM content.func_load_saved_posts_keyset($1, $2, $3, $4)`
	rows, err := postgres.ReadDB().QueryContext(ctx, query, userID, beforeCreatedAt, beforeID, limit)
	if err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de charger les publications sauvegardées.",
			err,
		)
	}
	defer func() {
		if err := rows.Close(); err != nil {
			numan_log.Warn(ctx).Dep(numan_log.DepPostgres).Operation("func_load_saved_posts_keyset").Err(err).Msg("postgres_rows_close_failed")
		}
	}()

	capLimit := int(limit)
	if capLimit < 0 {
		capLimit = 0
	} else if capLimit > 100 {
		capLimit = 100
	}
	saveds := make([]saved_models.SavedPayload, 0, capLimit)
	for rows.Next() {
		var s saved_models.SavedPayload
		if err := rows.Scan(&s.ID, &s.UserID, &s.PostID, &s.CreatedAt); err != nil {
			return nil, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Impossible de scanner les données du post sauvegardé.",
				err,
			)
		}
		saveds = append(saveds, s)
	}

	if err := rows.Err(); err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible d'itérer sur les publications sauvegardées.",
			err,
		)
	}

	return saveds, nil
}
