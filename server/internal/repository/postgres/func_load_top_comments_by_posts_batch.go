package postgres

import (
	"context"
	"net/http"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/comment_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/postgres"
	"github.com/lib/pq"
)

// FuncLoadTopCommentsByPostsBatch charge en une seule requête PostgreSQL (ROW_NUMBER()) les meilleurs
// commentaires de plusieurs publications, triés par (score DESC, created_at ASC, id ASC).
func FuncLoadTopCommentsByPostsBatch(ctx context.Context, postIDs []int64, limitPerPost int64) (map[int64][]comment_models.CommentPayload, error) {
	if len(postIDs) == 0 || limitPerPost <= 0 {
		return map[int64][]comment_models.CommentPayload{}, nil
	}
	if postgres.ReadDB() == nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Le service de base de données est momentanément indisponible.",
			numan_error.New("PostgreSQL connection 'PostgresDB' is not initialized"),
		)
	}

	query := `SELECT id, post_id, user_id, content, visibility, like_count, score, created_at, updated_at FROM content.func_load_top_comments_by_posts_batch($1, $2)`
	rows, err := postgres.ReadDB().QueryContext(ctx, query, pq.Array(postIDs), limitPerPost)
	if err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de charger les commentaires en lot.",
			err,
		)
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil {
			numan_log.Warn(ctx).Dep(numan_log.DepPostgres).Operation("func_load_top_comments_by_posts_batch").Err(closeErr).Msg("postgres_rows_close_failed")
		}
	}()

	out := make(map[int64][]comment_models.CommentPayload, len(postIDs))
	for rows.Next() {
		var c comment_models.CommentPayload
		if err := rows.Scan(&c.ID, &c.PostID, &c.UserID, &c.Content, &c.Visibility, &c.LikeCount, &c.Score, &c.CreatedAt, &c.UpdatedAt); err != nil {
			return nil, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Impossible de scanner les données du commentaire.",
				err,
			)
		}
		out[c.PostID] = append(out[c.PostID], c)
	}
	if err := rows.Err(); err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible d'itérer sur les commentaires.",
			err,
		)
	}
	return out, nil
}
