package postgres

import (
	"context"
	"net/http"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/postgres"
)

func FuncLoadPostIDsByTagPaginated(ctx context.Context, tag string, offset, limit int64, lang ...int) ([]int64, error) {
	if postgres.ReadDB() == nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Le service de base de données est momentanément indisponible.",
			numan_error.New("PostgreSQL connection 'PostgresDB' is not initialized"),
		)
	}

	var (
		query string
		args  []any
	)
	if len(lang) > 0 && lang[0] >= 0 {
		query = `SELECT id FROM content.func_load_post_ids_by_tag_paginated($1, $2::integer, $3::integer, $4::smallint)`
		args = []any{tag, offset, limit, lang[0]}
	} else {
		query = `SELECT id FROM content.func_load_post_ids_by_tag_paginated($1, $2::integer, $3::integer)`
		args = []any{tag, offset, limit}
	}
	rows, err := postgres.ReadDB().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de charger les publications par tag.",
			err,
		)
	}
	defer func() {
		if err := rows.Close(); err != nil {
			numan_log.Warn(ctx).Dep(numan_log.DepPostgres).Operation("func_load_post_ids_by_tag_paginated").Err(err).Msg("postgres_rows_close_failed")
		}
	}()

	ids := make([]int64, 0)
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err == nil {
			ids = append(ids, id)
		}
	}

	if err := rows.Err(); err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible d'itérer sur les publications par tag.",
			err,
		)
	}

	return ids, nil
}
