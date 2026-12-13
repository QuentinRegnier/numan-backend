package postgres

import (
	"context"
	"net/http"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/postgres"
)

// FuncLoadPostReposters retourne la liste des user_id ayant republié un post (pour réhydratation L1).
func FuncLoadPostReposters(ctx context.Context, originalPostID int64, limit int) ([]int64, error) {
	if postgres.ReadDB() == nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Le service de base de données est momentanément indisponible.",
			numan_error.New("PostgreSQL connection 'PostgresDB' is not initialized"),
		)
	}

	rows, err := postgres.ReadDB().QueryContext(ctx, `SELECT * FROM content.func_load_post_reposters($1, $2)`, originalPostID, limit)
	if err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de charger les auteurs de republications.",
			err,
		)
	}
	defer func() { _ = rows.Close() }()

	var userIDs []int64
	for rows.Next() {
		var uid int64
		if err := rows.Scan(&uid); err != nil {
			numan_log.Warn(ctx).Dep(numan_log.DepPostgres).Operation("func_load_post_reposters").Err(err).Msg("postgres_corrupted_reposter_row_skipped")
			continue
		}
		if uid > 0 {
			userIDs = append(userIDs, uid)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Erreur lors de l'itération sur les auteurs de republications.",
			err,
		)
	}
	return userIDs, nil
}
