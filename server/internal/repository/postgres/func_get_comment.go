package postgres

import (
	"context"
	"database/sql"
	"net/http"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/comment_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/postgres"
	"github.com/lib/pq"
)

// FuncGetComment récupère l'intégralité d'un commentaire depuis L3 via sa fonction SQL dédiée.
func FuncGetComment(ctx context.Context, commentID int64) (comment_models.CommentPayload, error) {
	if postgres.ReadDB() == nil {
		return comment_models.CommentPayload{}, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Le service de base de données est momentanément indisponible.",
			numan_error.New("PostgreSQL connection 'PostgresDB' is not initialized"),
		)
	}

	var c comment_models.CommentPayload

	query := `SELECT id, post_id, user_id, content, visibility, like_count, score, created_at, updated_at FROM content.func_get_comment($1)`
	err := postgres.ReadDB().QueryRowContext(ctx, query, commentID).Scan(
		&c.ID, &c.PostID, &c.UserID, &c.Content, &c.Visibility, &c.LikeCount, &c.Score, &c.CreatedAt, &c.UpdatedAt,
	)

	if err != nil {
		if numan_error.Is(err, sql.ErrNoRows) {
			return comment_models.CommentPayload{}, numan_error.NewNotFound(
				numan_error.CodeNotFound,
				"Commentaire introuvable.",
				numan_error.Errorf("comment %d was not found in PostgreSQL (L3)", commentID),
			)
		}
		return comment_models.CommentPayload{}, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de récupérer le commentaire.",
			err,
		)
	}

	return c, nil
}

// FuncLoadCommentsByIDs charge un lot de commentaires en 1 seule requête SQL (identique à content.func_get_comment).
func FuncLoadCommentsByIDs(ctx context.Context, commentIDs []int64) ([]comment_models.CommentPayload, error) {
	if len(commentIDs) == 0 {
		return []comment_models.CommentPayload{}, nil
	}
	if postgres.ReadDB() == nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Le service de base de données est momentanément indisponible.",
			numan_error.New("PostgreSQL connection 'PostgresDB' is not initialized"),
		)
	}

	const query = `SELECT c.id, c.post_id, c.user_id, c.content, c.visibility, c.like_count, c.score, c.created_at, c.updated_at FROM content.comments c WHERE c.id = ANY($1)`
	rows, err := postgres.ReadDB().QueryContext(ctx, query, pq.Array(commentIDs))
	if err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de récupérer les commentaires en lot.",
			err,
		)
	}
	defer func() {
		if errClose := rows.Close(); errClose != nil {
			numan_log.Warn(ctx).Dep(numan_log.DepPostgres).Operation("func_load_comments_by_ids").Err(errClose).Msg("postgres_rows_close_failed")
		}
	}()

	comments := make([]comment_models.CommentPayload, 0, len(commentIDs))
	for rows.Next() {
		var c comment_models.CommentPayload
		if errScan := rows.Scan(
			&c.ID, &c.PostID, &c.UserID, &c.Content, &c.Visibility, &c.LikeCount, &c.Score, &c.CreatedAt, &c.UpdatedAt,
		); errScan != nil {
			return nil, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Impossible de lire les commentaires en lot.",
				errScan,
			)
		}
		comments = append(comments, c)
	}
	if errErr := rows.Err(); errErr != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible d'itérer sur les commentaires en lot.",
			errErr,
		)
	}
	return comments, nil
}
