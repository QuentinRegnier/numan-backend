package postgres

import (
	"context"
	"database/sql"
	"net/http"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/postgres"
	"github.com/lib/pq"
)

// FuncGetRelationState interroge directement la fonction SQL compilée pour obtenir l'état.
func FuncGetRelationState(ctx context.Context, callerID int64, targetID int64) (int, error) {
	if postgres.ReadDB() == nil {
		return 0, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Le service de base de données est momentanément indisponible.",
			numan_error.New("PostgreSQL connection 'PostgresDB' is not initialized"),
		)
	}

	query := `SELECT auth.func_get_relation_state($1, $2)`

	var state int
	err := postgres.ReadDB().QueryRowContext(ctx, query, callerID, targetID).Scan(&state)
	if err != nil {
		if numan_error.Is(err, sql.ErrNoRows) {
			return 0, nil
		}
		return 0, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de vérifier l'état de la relation.",
			err,
		)
	}

	return state, nil
}

// FuncGetRelationStatesBatch résout en 1 seule requête SQL l'état relationnel
// de callerID vers un lot de targetIDs (sémantique identique à auth.func_get_relation_state :
// les cibles absentes de auth.relations valent 0).
func FuncGetRelationStatesBatch(ctx context.Context, callerID int64, targetIDs []int64) (map[int64]int, error) {
	out := make(map[int64]int, len(targetIDs))
	if len(targetIDs) == 0 {
		return out, nil
	}
	if postgres.ReadDB() == nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Le service de base de données est momentanément indisponible.",
			numan_error.New("PostgreSQL connection 'PostgresDB' is not initialized"),
		)
	}

	const query = `SELECT r.secondary_id, r.state::integer FROM auth.relations r WHERE r.primary_id = $1 AND r.secondary_id = ANY($2)`
	rows, err := postgres.ReadDB().QueryContext(ctx, query, callerID, pq.Array(targetIDs))
	if err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de vérifier les états de relation en lot.",
			err,
		)
	}
	defer func() {
		if errClose := rows.Close(); errClose != nil {
			numan_log.Warn(ctx).Dep(numan_log.DepPostgres).Operation("func_get_relation_states_batch").Err(errClose).Msg("postgres_rows_close_failed")
		}
	}()

	for rows.Next() {
		var targetID int64
		var state int
		if errScan := rows.Scan(&targetID, &state); errScan != nil {
			return nil, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Impossible de lire les états de relation en lot.",
				errScan,
			)
		}
		out[targetID] = state
	}
	if errErr := rows.Err(); errErr != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible d'itérer sur les états de relation en lot.",
			errErr,
		)
	}

	return out, nil
}
