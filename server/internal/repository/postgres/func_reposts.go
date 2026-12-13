package postgres

import (
	"context"
	"database/sql"
	"net/http"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/repost_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/postgres"
)

func scanRepostRows(ctx context.Context, rows *sql.Rows, opName string) ([]repost_models.RepostPayload, error) {
	if rows == nil {
		return []repost_models.RepostPayload{}, nil
	}
	var results []repost_models.RepostPayload
	for rows.Next() {
		var r repost_models.RepostPayload
		var deletedAt sql.NullInt64
		if err := rows.Scan(
			&r.ID,
			&r.UserID,
			&r.OriginalPostID,
			&r.CreatedAt,
			&deletedAt,
		); err != nil {
			numan_log.Warn(ctx).Dep(numan_log.DepPostgres).Operation(opName).Err(err).Msg("postgres_corrupted_repost_row_skipped")
			continue
		}
		if deletedAt.Valid {
			val := deletedAt.Int64
			r.DeletedAt = &val
		}
		results = append(results, r)
	}
	if err := rows.Err(); err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Erreur lors de l'itération sur les republications.",
			err,
		)
	}
	return results, nil
}

// FuncGetRepostByID récupère une republication par son ID depuis L3 PostgreSQL.
func FuncGetRepostByID(ctx context.Context, repostID int64) (repost_models.RepostPayload, error) {
	if postgres.ReadDB() == nil {
		return repost_models.RepostPayload{}, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Le service de base de données est momentanément indisponible.",
			numan_error.New("PostgreSQL connection 'PostgresDB' is not initialized"),
		)
	}

	rows, err := postgres.ReadDB().QueryContext(ctx, `SELECT * FROM content.func_get_repost_by_id($1)`, repostID)
	if err != nil {
		return repost_models.RepostPayload{}, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de lire la republication.",
			err,
		)
	}
	defer func() { _ = rows.Close() }()

	items, err := scanRepostRows(ctx, rows, "func_get_repost_by_id")
	if err != nil {
		return repost_models.RepostPayload{}, err
	}
	if len(items) == 0 {
		return repost_models.RepostPayload{}, numan_error.NewNotFound(
			numan_error.CodeNotFound,
			"Republication introuvable.",
			nil,
		)
	}
	return items[0], nil
}

// FuncGetUserRepostForPost récupère la republication active d'un utilisateur pour un post original donné.
func FuncGetUserRepostForPost(ctx context.Context, userID, originalPostID int64) (repost_models.RepostPayload, error) {
	if postgres.ReadDB() == nil {
		return repost_models.RepostPayload{}, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Le service de base de données est momentanément indisponible.",
			numan_error.New("PostgreSQL connection 'PostgresDB' is not initialized"),
		)
	}

	rows, err := postgres.ReadDB().QueryContext(ctx, `SELECT * FROM content.func_get_user_repost_for_post($1, $2)`, userID, originalPostID)
	if err != nil {
		return repost_models.RepostPayload{}, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de vérifier la republication.",
			err,
		)
	}
	defer func() { _ = rows.Close() }()

	items, err := scanRepostRows(ctx, rows, "func_get_user_repost_for_post")
	if err != nil {
		return repost_models.RepostPayload{}, err
	}
	if len(items) == 0 {
		return repost_models.RepostPayload{}, numan_error.NewNotFound(
			numan_error.CodeNotFound,
			"Aucune republication trouvée.",
			nil,
		)
	}
	return items[0], nil
}

// FuncLoadUserRepostsKeyset charge les republications actives d'un utilisateur depuis L3 PostgreSQL.
func FuncLoadUserRepostsKeyset(ctx context.Context, userID int64, limit, offset int) ([]repost_models.RepostPayload, error) {
	if postgres.ReadDB() == nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Le service de base de données est momentanément indisponible.",
			numan_error.New("PostgreSQL connection 'PostgresDB' is not initialized"),
		)
	}

	rows, err := postgres.ReadDB().QueryContext(ctx, `SELECT * FROM content.func_load_user_reposts_keyset($1, $2, $3)`, userID, limit, offset)
	if err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de charger les republications de l'utilisateur.",
			err,
		)
	}
	defer func() { _ = rows.Close() }()

	return scanRepostRows(ctx, rows, "func_load_user_reposts_keyset")
}
