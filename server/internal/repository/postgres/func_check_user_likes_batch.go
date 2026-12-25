package postgres

import (
	"context"
	"net/http"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/postgres"
	"github.com/lib/pq"
)

// FuncCheckUserLikesBatch retourne, en une seule requête PostgreSQL, la liste des targetIDs
// likés par userID pour le targetType donné (sans limite de pagination).
func FuncCheckUserLikesBatch(ctx context.Context, targetType int, userID int64, targetIDs []int64) ([]int64, error) {
	if len(targetIDs) == 0 || userID <= 0 {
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

	const query = `SELECT target_id FROM content.func_check_user_likes_batch($1, $2, $3)`
	rows, err := postgres.ReadDB().QueryContext(ctx, query, targetType, userID, pq.Array(targetIDs))
	if err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de vérifier les likes en lot.",
			err,
		)
	}
	defer func() {
		if err := rows.Close(); err != nil {
			numan_log.Warn(ctx).Dep(numan_log.DepPostgres).Operation("func_check_user_likes_batch").Err(err).Msg("postgres_rows_close_failed")
		}
	}()

	likedIDs := make([]int64, 0, len(targetIDs))
	for rows.Next() {
		var targetID int64
		if err := rows.Scan(&targetID); err != nil {
			return nil, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Impossible de lire les likes en lot.",
				err,
			)
		}
		likedIDs = append(likedIDs, targetID)
	}

	if err := rows.Err(); err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible d'itérer sur les likes en lot.",
			err,
		)
	}

	return likedIDs, nil
}
