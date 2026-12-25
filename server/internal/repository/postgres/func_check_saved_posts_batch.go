package postgres

import (
	"context"
	"net/http"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/postgres"
	"github.com/lib/pq"
)

// FuncCheckSavedPostsBatch retourne, en une seule requête PostgreSQL, la liste des postIDs
// sauvegardés par userID parmi postIDs (sans limite de pagination).
func FuncCheckSavedPostsBatch(ctx context.Context, userID int64, postIDs []int64) ([]int64, error) {
	if len(postIDs) == 0 || userID <= 0 {
		return []int64{}, nil
	}
	if postgres.ReadDB() == nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Le service de base de données est momentanément indisponible.",
			numan_error.New("PostgreSQL connection 'PostgresDB' is not initialized"),
		)
	}

	const query = `SELECT post_id FROM content.func_check_saved_posts_batch($1, $2)`
	rows, err := postgres.ReadDB().QueryContext(ctx, query, userID, pq.Array(postIDs))
	if err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de vérifier les publications sauvegardées en lot.",
			err,
		)
	}
	defer func() {
		if err := rows.Close(); err != nil {
			numan_log.Warn(ctx).Dep(numan_log.DepPostgres).Operation("func_check_saved_posts_batch").Err(err).Msg("postgres_rows_close_failed")
		}
	}()

	savedIDs := make([]int64, 0, len(postIDs))
	for rows.Next() {
		var postID int64
		if err := rows.Scan(&postID); err != nil {
			return nil, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Impossible de lire les publications sauvegardées en lot.",
				err,
			)
		}
		savedIDs = append(savedIDs, postID)
	}

	if err := rows.Err(); err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible d'itérer sur les publications sauvegardées en lot.",
			err,
		)
	}

	return savedIDs, nil
}
