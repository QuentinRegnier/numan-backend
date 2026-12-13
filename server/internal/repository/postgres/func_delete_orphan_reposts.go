package postgres

import (
	"context"
	"net/http"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/postgres"
)

// OrphanRepostRecord représente un pointeur de republication orphelin purgé en L3 PostgreSQL.
type OrphanRepostRecord struct {
	RepostID       int64
	UserID         int64
	OriginalPostID int64
}

// FuncDeleteOrphanReposts soft-delete en L3 PostgreSQL les republications dont le post parent
// est supprimé, modéré ou non public, et retourne les entrées purgées pour nettoyer L2 et L1.
func FuncDeleteOrphanReposts(ctx context.Context) ([]OrphanRepostRecord, error) {
	if postgres.WriteDB() == nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Le service de base de données est momentanément indisponible.",
			numan_error.New("PostgreSQL connection 'PostgresDB' is not initialized"),
		)
	}

	rows, err := postgres.WriteDB().QueryContext(ctx, `SELECT * FROM content.func_delete_orphan_reposts()`)
	if err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de purger les republications orphelines.",
			err,
		)
	}
	defer func() { _ = rows.Close() }()

	var orphans []OrphanRepostRecord
	for rows.Next() {
		var rec OrphanRepostRecord
		if err := rows.Scan(&rec.RepostID, &rec.UserID, &rec.OriginalPostID); err != nil {
			numan_log.Warn(ctx).Dep(numan_log.DepPostgres).Operation("func_delete_orphan_reposts").Err(err).Msg("postgres_corrupted_orphan_repost_row_skipped")
			continue
		}
		orphans = append(orphans, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Erreur lors de l'itération sur les republications orphelines.",
			err,
		)
	}
	return orphans, nil
}
