package postgres

import (
	"context"
	"net/http"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/postgres"
	"github.com/lib/pq"
)

// graphSeedPayload est une structure ultra-légère dédiée à l'initialisation de la mémoire
type graphSeedPayload struct {
	ID               int64
	Hashtags         []string
	IndirectHashtags []string // ✅ NOUVEAU
	CreatedAt        time.Time
	Lang             int
}

// FuncLoadPostsForGraphSeeding ramène l'historique sémantique complet trié du plus vieux au plus récent
func FuncLoadPostsForGraphSeeding(ctx context.Context) ([]graphSeedPayload, error) {
	if postgres.ReadDB() == nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Le service de base de données est momentanément indisponible.",
			numan_error.New("PostgreSQL connection 'PostgresDB' is not initialized"),
		)
	}

	query := `SELECT id, hashtags, indirect_hashtags, created_at, lang FROM content.func_load_posts_for_graph_seeding()`

	rows, err := postgres.ReadDB().QueryContext(ctx, query)
	if err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de charger les données pour l'amorçage du graphe.",
			err,
		)
	}
	defer func() {
		if err := rows.Close(); err != nil {
			numan_log.Warn(ctx).Dep(numan_log.DepPostgres).Operation("func_load_posts_for_graph_seeding").Err(err).Msg("postgres_rows_close_failed")
		}
	}()

	cols, err := rows.Columns()
	if err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de lire les colonnes d'amorçage du graphe.",
			err,
		)
	}
	hasLangCol := len(cols) >= 5

	seeds := make([]graphSeedPayload, 0)
	for rows.Next() {
		var p graphSeedPayload
		var scanErr error
		if hasLangCol {
			scanErr = rows.Scan(&p.ID, pq.Array(&p.Hashtags), pq.Array(&p.IndirectHashtags), &p.CreatedAt, &p.Lang)
		} else {
			scanErr = rows.Scan(&p.ID, pq.Array(&p.Hashtags), pq.Array(&p.IndirectHashtags), &p.CreatedAt)
		}
		if scanErr == nil {
			seeds = append(seeds, p)
		}
	}

	if err := rows.Err(); err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible d'itérer sur les données d'amorçage du graphe.",
			err,
		)
	}

	return seeds, nil
}
