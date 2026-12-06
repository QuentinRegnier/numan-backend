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

type timeDecayPost struct {
	ID               int64
	UserID           int64
	LikeCount        int
	CommentCount     int
	ViewCount        int
	HasMedia         bool
	MediaCount       int
	CreatedAt        time.Time
	Hashtags         []string
	IndirectHashtags []string // ✅ NOUVEAU
	Visibility       int
	PriorityLevel    int
	ReportCount      int
	Lang             int
}

func FuncLoadPostsForTimeDecay(ctx context.Context, minAge, maxAge string) ([]timeDecayPost, error) {
	if postgres.ReadDB() == nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Le service de base de données est momentanément indisponible.",
			numan_error.New("PostgreSQL connection 'PostgresDB' is not initialized"),
		)
	}

	query := `SELECT id, like_count, comment_count, view_count, has_media, created_at, hashtags, indirect_hashtags, visibility, priority_level, report_count, lang, media_count, user_id FROM content.func_load_posts_for_time_decay($1::interval, $2::interval)`

	rows, err := postgres.ReadDB().QueryContext(ctx, query, minAge, maxAge)
	if err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de charger les publications pour la décroissance temporelle.",
			err,
		)
	}
	defer func() {
		if err := rows.Close(); err != nil {
			numan_log.Warn(ctx).Dep(numan_log.DepPostgres).Operation("func_load_posts_for_time_decay").Err(err).Msg("postgres_rows_close_failed")
		}
	}()

	cols, err := rows.Columns()
	if err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de lire les colonnes des publications pour la décroissance temporelle.",
			err,
		)
	}
	hasExtendedCols := len(cols) >= 14

	posts := make([]timeDecayPost, 0)
	for rows.Next() {
		var p timeDecayPost
		var err error
		if hasExtendedCols {
			err = rows.Scan(
				&p.ID, &p.LikeCount, &p.CommentCount, &p.ViewCount, &p.HasMedia, &p.CreatedAt,
				pq.Array(&p.Hashtags), pq.Array(&p.IndirectHashtags), &p.Visibility, &p.PriorityLevel, &p.ReportCount,
				&p.Lang, &p.MediaCount, &p.UserID,
			)
		} else {
			err = rows.Scan(
				&p.ID, &p.LikeCount, &p.CommentCount, &p.ViewCount, &p.HasMedia, &p.CreatedAt,
				pq.Array(&p.Hashtags), pq.Array(&p.IndirectHashtags), &p.Visibility, &p.PriorityLevel, &p.ReportCount,
			)
		}
		if err == nil {
			if p.MediaCount == 0 && p.HasMedia {
				p.MediaCount = 1
			}
			posts = append(posts, p)
		}
	}

	if err := rows.Err(); err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible d'itérer sur les publications pour la décroissance temporelle.",
			err,
		)
	}

	return posts, nil
}
