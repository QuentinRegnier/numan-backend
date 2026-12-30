package postgres

import (
	"context"
	"net/http"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/postgres"
	"github.com/lib/pq"
)

// UserTrustAndGradeRow représente les 4 colonnes minimales nécessaires au scoring de signalement/modération.
type UserTrustAndGradeRow struct {
	ID         int64
	TrustScore float64
	Grade      int
	Banned     bool
}

// FuncLoadUsersTrustAndGradeByIDs charge en 1 seule requête SQL (ANY($1)) les colonnes
// (id, trust_score, grade, banned) sans joindre auth.user_settings ni charger le profil complet.
func FuncLoadUsersTrustAndGradeByIDs(ctx context.Context, userIDs []int64) (map[int64]UserTrustAndGradeRow, error) {
	if len(userIDs) == 0 {
		return map[int64]UserTrustAndGradeRow{}, nil
	}
	db := postgres.ReadDB()
	if db == nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Le service de base de données est momentanément indisponible.",
			numan_error.New("PostgreSQL connection 'PostgresDB' is not initialized"),
		)
	}

	rows, err := db.QueryContext(ctx, `SELECT id, trust_score, grade, banned FROM auth.users WHERE id = ANY($1)`, pq.Array(userIDs))
	if err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de charger les scores de confiance utilisateur.",
			err,
		)
	}
	defer func() {
		if errClose := rows.Close(); errClose != nil {
			numan_log.Warn(ctx).Dep(numan_log.DepPostgres).Operation("func_load_users_trust_and_grade_by_ids").Err(errClose).Msg("postgres_rows_close_failed")
		}
	}()

	out := make(map[int64]UserTrustAndGradeRow, len(userIDs))
	for rows.Next() {
		var r UserTrustAndGradeRow
		if errScan := rows.Scan(&r.ID, &r.TrustScore, &r.Grade, &r.Banned); errScan != nil {
			return nil, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Impossible de scanner les scores de confiance utilisateur.",
				errScan,
			)
		}
		if r.ID > 0 {
			out[r.ID] = r
		}
	}
	if errErr := rows.Err(); errErr != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible d'itérer sur les scores de confiance utilisateur.",
			errErr,
		)
	}
	return out, nil
}
