package postgres

import (
	"context"
	"net/http"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/postgres"
)

// FuncDeleteOrphanReactions appelle la fonction SQL pour purger les réactions orphelines
// et retourne la liste des message_ids concernés.
func FuncDeleteOrphanReactions(ctx context.Context) ([]int64, error) {
	if postgres.WriteDB() == nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Le service de base de données est momentanément indisponible.",
			numan_error.New("PostgreSQL connection 'PostgresDB' is not initialized"),
		)
	}

	query := `SELECT message_id FROM messaging.func_delete_orphan_reactions()`

	rows, err := postgres.WriteDB().QueryContext(ctx, query)
	if err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible d'exécuter la purge des réactions orphelines.",
			err,
		)
	}
	defer func() {
		if err := rows.Close(); err != nil {
			numan_log.Warn(ctx).Dep(numan_log.DepPostgres).Operation("func_delete_orphan_reactions").Err(err).Msg("postgres_rows_close_failed")
		}
	}()

	orphanMessageIDs := make([]int64, 0)
	for rows.Next() {
		var messageID int64
		if err := rows.Scan(&messageID); err == nil {
			orphanMessageIDs = append(orphanMessageIDs, messageID)
		}
	}

	if err := rows.Err(); err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible d'itérer sur les réactions orphelines.",
			err,
		)
	}

	return orphanMessageIDs, nil
}
