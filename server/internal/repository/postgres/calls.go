package postgres

import (
	"bytes"
	"context"
	"database/sql"
	"net/http"
	"strconv"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/article_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/post_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/lib/pq"
)

var (
	emptyPGStringSlice  = []string{}
	emptyPGInt64Slice   = []int64{}
	emptyPGFloat32Slice = []float32{}
)

// pgStringSlice décode un tableau PostgreSQL text[] en évitant toute allocation pour "{}" ou NULL,
// et sans passer par pq.StringArray.scanBytes sur les tableaux simples non quotés.
type pgStringSlice []string

func (s *pgStringSlice) Scan(src any) error {
	if src == nil {
		*s = nil
		return nil
	}
	var b []byte
	switch v := src.(type) {
	case []byte:
		b = v
	case string:
		if v == "{}" {
			*s = emptyPGStringSlice
			return nil
		}
		if v == "" {
			*s = nil
			return nil
		}
		var fallback pq.StringArray
		if err := fallback.Scan(v); err != nil {
			return err
		}
		*s = []string(fallback)
		return nil
	default:
		var fallback pq.StringArray
		if err := fallback.Scan(src); err != nil {
			return err
		}
		*s = []string(fallback)
		return nil
	}
	if len(b) == 2 && b[0] == '{' && b[1] == '}' {
		*s = emptyPGStringSlice
		return nil
	}
	if len(b) < 2 || b[0] != '{' || b[len(b)-1] != '}' || bytes.IndexAny(b, "\"\\") >= 0 {
		var fallback pq.StringArray
		if err := fallback.Scan(b); err != nil {
			return err
		}
		*s = []string(fallback)
		return nil
	}
	inner := b[1 : len(b)-1]
	count := bytes.Count(inner, []byte{','}) + 1
	out := make([]string, 0, count)
	start := 0
	for i := 0; i <= len(inner); i++ {
		if i == len(inner) || inner[i] == ',' {
			tok := inner[start:i]
			if len(tok) == 4 && string(tok) == "NULL" {
				out = append(out, "")
			} else {
				out = append(out, string(tok))
			}
			start = i + 1
		}
	}
	*s = out
	return nil
}

// pgInt64Slice décode un tableau PostgreSQL bigint[] sans allocation sur "{}" ni pq.Int64Array.
type pgInt64Slice []int64

func (s *pgInt64Slice) Scan(src any) error {
	if src == nil {
		*s = nil
		return nil
	}
	var b []byte
	switch v := src.(type) {
	case []byte:
		b = v
	case string:
		if v == "{}" {
			*s = emptyPGInt64Slice
			return nil
		}
		if v == "" {
			*s = nil
			return nil
		}
		var fallback pq.Int64Array
		if err := fallback.Scan(v); err != nil {
			return err
		}
		*s = []int64(fallback)
		return nil
	default:
		var fallback pq.Int64Array
		if err := fallback.Scan(src); err != nil {
			return err
		}
		*s = []int64(fallback)
		return nil
	}
	if len(b) == 2 && b[0] == '{' && b[1] == '}' {
		*s = emptyPGInt64Slice
		return nil
	}
	if len(b) < 2 || b[0] != '{' || b[len(b)-1] != '}' {
		var fallback pq.Int64Array
		if err := fallback.Scan(b); err != nil {
			return err
		}
		*s = []int64(fallback)
		return nil
	}
	inner := b[1 : len(b)-1]
	count := bytes.Count(inner, []byte{','}) + 1
	out := make([]int64, 0, count)
	start := 0
	for i := 0; i <= len(inner); i++ {
		if i == len(inner) || inner[i] == ',' {
			val, err := strconv.ParseInt(string(inner[start:i]), 10, 64)
			if err != nil {
				var fallback pq.Int64Array
				if errFb := fallback.Scan(b); errFb != nil {
					return errFb
				}
				*s = []int64(fallback)
				return nil
			}
			out = append(out, val)
			start = i + 1
		}
	}
	*s = out
	return nil
}

// pgFloat32Slice décode un tableau PostgreSQL real[] sans allocation sur "{}".
type pgFloat32Slice []float32

func (s *pgFloat32Slice) Scan(src any) error {
	if src == nil {
		*s = nil
		return nil
	}
	var b []byte
	switch v := src.(type) {
	case []byte:
		b = v
	case string:
		if v == "{}" {
			*s = emptyPGFloat32Slice
			return nil
		}
		if v == "" {
			*s = nil
			return nil
		}
		var fallback pq.Float32Array
		if err := fallback.Scan(v); err != nil {
			return err
		}
		*s = []float32(fallback)
		return nil
	default:
		var fallback pq.Float32Array
		if err := fallback.Scan(src); err != nil {
			return err
		}
		*s = []float32(fallback)
		return nil
	}
	if len(b) == 2 && b[0] == '{' && b[1] == '}' {
		*s = emptyPGFloat32Slice
		return nil
	}
	if len(b) < 2 || b[0] != '{' || b[len(b)-1] != '}' {
		var fallback pq.Float32Array
		if err := fallback.Scan(b); err != nil {
			return err
		}
		*s = []float32(fallback)
		return nil
	}
	inner := b[1 : len(b)-1]
	count := bytes.Count(inner, []byte{','}) + 1
	out := make([]float32, 0, count)
	start := 0
	for i := 0; i <= len(inner); i++ {
		if i == len(inner) || inner[i] == ',' {
			val, err := strconv.ParseFloat(string(inner[start:i]), 32)
			if err != nil {
				var fallback pq.Float32Array
				if errFb := fallback.Scan(b); errFb != nil {
					return errFb
				}
				*s = []float32(fallback)
				return nil
			}
			out = append(out, float32(val))
			start = i + 1
		}
	}
	*s = out
	return nil
}

// scanPosts mutualise la logique d'itération et de scan des lignes (DRY).
func scanPosts(ctx context.Context, rows *sql.Rows) ([]post_models.PostPayload, error) {
	return scanPostsWithCap(ctx, rows, 16)
}

// scanPostsWithCap est la variante de scanPosts acceptant une capacité initiale
// pré-calculée (ex: limit ou len(postIDs)) pour éviter les réallocations de slice.
func scanPostsWithCap(ctx context.Context, rows *sql.Rows, expectedCap int) ([]post_models.PostPayload, error) {
	if rows == nil {
		return []post_models.PostPayload{}, nil
	}

	cols, err := rows.Columns()
	if err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de lire les colonnes des résultats des publications.",
			err,
		)
	}
	hasLangCol := len(cols) >= 23
	hasRepostCountCol := len(cols) >= 24

	if expectedCap <= 0 {
		expectedCap = 16
	} else if expectedCap > 1000 {
		expectedCap = 1000
	}
	posts := make([]post_models.PostPayload, 0, expectedCap)

	var p post_models.PostPayload
	var location sql.NullString
	var hashtags pgStringSlice
	var indirectHashtags pgStringSlice
	var identifiers pgInt64Slice
	var mediaIDs pgInt64Slice
	var vector pgFloat32Slice

	var scanDestBuf [24]any
	scanDest := scanDestBuf[:22]
	scanDest[0] = &p.ID
	scanDest[1] = &p.UserID
	scanDest[2] = &p.Content
	scanDest[3] = &hashtags
	scanDest[4] = &indirectHashtags
	scanDest[5] = &identifiers
	scanDest[6] = &mediaIDs
	scanDest[7] = &p.Visibility
	scanDest[8] = &p.PriorityLevel
	scanDest[9] = &location
	scanDest[10] = &p.CreatedAt
	scanDest[11] = &p.UpdatedAt
	scanDest[12] = &p.LikeCount
	scanDest[13] = &p.CommentCount
	scanDest[14] = &p.ViewCount
	scanDest[15] = &p.ReportCount
	scanDest[16] = &p.HasMedia
	scanDest[17] = &vector
	scanDest[18] = &p.VectorVersion
	scanDest[19] = &p.TelemetryDwellSum
	scanDest[20] = &p.TelemetryDwellSq
	scanDest[21] = &p.TelemetryClicks
	if hasLangCol {
		scanDest = append(scanDest, &p.Lang)
	}
	if hasRepostCountCol {
		scanDest = append(scanDest, &p.RepostCount)
	}

	for rows.Next() {
		p = post_models.PostPayload{}
		location = sql.NullString{}
		hashtags = nil
		indirectHashtags = nil
		identifiers = nil
		mediaIDs = nil
		vector = nil

		err := rows.Scan(scanDest...)

		if err != nil {
			numan_log.Warn(ctx).Dep(numan_log.DepPostgres).Operation("scan_posts").Err(err).Msg("postgres_corrupted_post_row_skipped")
			continue // On ignore la ligne corrompue et on passe à la suivante
		}

		if location.Valid {
			p.Location = location.String
		}
		p.Hashtags = []string(hashtags)
		p.IndirectHashtags = []string(indirectHashtags)
		p.Identifiers = []int64(identifiers)
		p.MediaIDs = []int64(mediaIDs)
		p.Vector = []float32(vector)

		posts = append(posts, p)
	}

	if err := rows.Err(); err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible d'itérer sur les données des publications.",
			err,
		)
	}

	return posts, nil
}

// scanArticleRows mutualise la logique d'itération et de scan des lignes d'articles.
func scanArticleRows(rows *sql.Rows) ([]article_models.ArticlePayload, error) {
	if rows == nil {
		return []article_models.ArticlePayload{}, nil
	}

	articles := make([]article_models.ArticlePayload, 0)
	for rows.Next() {
		var a article_models.ArticlePayload
		var expiresAt sql.NullInt64

		err := rows.Scan(
			&a.ID,
			&a.Title,
			&a.Summary,
			&a.CoverMediaID,
			&a.MarkdownMediaID,
			pq.Array(&a.AttachmentMediaIDs),
			&a.PartnerURL,
			&a.Visibility,
			&expiresAt,
			&a.CreatedAt,
			&a.UpdatedAt,
		)
		if err != nil {
			return nil, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Impossible de décoder les données de l'article.",
				err,
			)
		}

		if a.AttachmentMediaIDs == nil {
			a.AttachmentMediaIDs = []int64{}
		}
		if expiresAt.Valid && expiresAt.Int64 > 0 {
			val := expiresAt.Int64
			a.ExpiresAt = &val
		}

		articles = append(articles, a)
	}

	if err := rows.Err(); err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Erreur lors du parcours des résultats des articles.",
			err,
		)
	}

	return articles, nil
}
