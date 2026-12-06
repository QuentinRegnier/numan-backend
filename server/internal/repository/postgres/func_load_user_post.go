package postgres

import (
	"context"
	"net/http"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/post_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/postgres"
)

// FuncLoadUserPostsKeyset charge les publications d'un utilisateur via content.func_load_user_posts_keyset.
// Le curseur est composé de (beforeCreatedAt, beforeID). Si les deux sont nil, la première page est renvoyée.
func FuncLoadUserPostsKeyset(ctx context.Context, userID int64, beforeCreatedAt *int64, beforeID *int64, limit int64) ([]post_models.PostPayload, error) {
	if postgres.ReadDB() == nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Le service de base de données est momentanément indisponible.",
			numan_error.New("PostgreSQL connection 'PostgresDB' is not initialized"),
		)
	}

	query := `SELECT * FROM content.func_load_user_posts_keyset($1, $2, $3, $4)`

	rows, err := postgres.ReadDB().QueryContext(ctx, query, userID, beforeCreatedAt, beforeID, limit)
	if err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de charger les publications de l'utilisateur.",
			err,
		)
	}
	defer func() {
		if err := rows.Close(); err != nil {
			numan_log.Warn(ctx).Dep(numan_log.DepPostgres).Operation("func_load_user_posts_keyset").Err(err).Msg("postgres_rows_close_failed")
		}
	}()

	// Error already wrapped by scanPosts; propagate it without wrapping again.
	return scanPosts(ctx, rows)
}
