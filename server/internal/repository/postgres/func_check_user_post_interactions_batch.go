package postgres

import (
	"context"
	"net/http"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/postgres"
	"github.com/lib/pq"
)

// FuncCheckUserPostInteractionsBatch retourne en une seule requête PostgreSQL
// (UNION ALL sur content.likes target_type=0 et content.saved) les postIDs likés (kind=0)
// et sauvegardés (kind=1) par userID parmi postIDs.
func FuncCheckUserPostInteractionsBatch(ctx context.Context, userID int64, postIDs []int64) ([]int64, []int64, error) {
	if len(postIDs) == 0 || userID <= 0 {
		return []int64{}, []int64{}, nil
	}
	if postgres.ReadDB() == nil {
		return nil, nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Le service de base de données est momentanément indisponible.",
			numan_error.New("PostgreSQL connection 'PostgresDB' is not initialized"),
		)
	}

	const query = `SELECT kind, post_id FROM content.func_check_user_post_interactions_batch($1, $2)`
	rows, err := postgres.ReadDB().QueryContext(ctx, query, userID, pq.Array(postIDs))
	if err != nil {
		return nil, nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de vérifier les interactions utilisateur en lot.",
			err,
		)
	}
	defer func() {
		if err := rows.Close(); err != nil {
			numan_log.Warn(ctx).Dep(numan_log.DepPostgres).Operation("func_check_user_post_interactions_batch").Err(err).Msg("postgres_rows_close_failed")
		}
	}()

	var likedIDs []int64
	var savedIDs []int64
	for rows.Next() {
		var kind int16
		var postID int64
		if err := rows.Scan(&kind, &postID); err != nil {
			return nil, nil, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Impossible de lire les interactions utilisateur en lot.",
				err,
			)
		}
		if kind == 0 {
			if likedIDs == nil {
				likedIDs = make([]int64, 0, len(postIDs))
			}
			likedIDs = append(likedIDs, postID)
		} else if kind == 1 {
			if savedIDs == nil {
				savedIDs = make([]int64, 0, len(postIDs))
			}
			savedIDs = append(savedIDs, postID)
		}
	}

	if err := rows.Err(); err != nil {
		return nil, nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible d'itérer sur les interactions utilisateur en lot.",
			err,
		)
	}

	return likedIDs, savedIDs, nil
}
