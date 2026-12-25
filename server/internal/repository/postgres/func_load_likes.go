package postgres

import (
	"context"
	"net/http"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/like_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/postgres"
)

// FuncLoadLikes charge les objets complets de likes pour permettre l'auto-guérison L2.
// On passe <= 0 pour targetID ou userID si on ne souhaite pas filtrer sur ces champs.
func FuncLoadLikes(ctx context.Context, targetType int, targetID int64, userID int64, limit int64, orderMode int64) ([]like_models.LikePayload, error) {
	if postgres.ReadDB() == nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Le service de base de données est momentanément indisponible.",
			numan_error.New("PostgreSQL connection 'PostgresDB' is not initialized"),
		)
	}

	// Préparation des paramètres pour gérer les valeurs NULL (le fallback par défaut de la fonction SQL)
	var pTargetType, pTargetID, pUserID any

	if targetType >= 0 {
		pTargetType = targetType
	}
	if targetID > 0 {
		pTargetID = targetID
	}
	if userID > 0 {
		pUserID = userID
	}

	query := `SELECT id, target_type, target_id, user_id, created_at 
	          FROM content.func_load_likes($1, $2, $3, $4, $5)`

	rows, err := postgres.ReadDB().QueryContext(ctx, query, pTargetType, pTargetID, pUserID, limit, orderMode)
	if err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de charger les likes.",
			err,
		)
	}
	defer func() {
		if err := rows.Close(); err != nil {
			numan_log.Warn(ctx).Dep(numan_log.DepPostgres).Operation("func_load_likes").Err(err).Msg("postgres_rows_close_failed")
		}
	}()

	likes := make([]like_models.LikePayload, 0)
	for rows.Next() {
		var l like_models.LikePayload
		var createdAt time.Time

		if err := rows.Scan(&l.ID, &l.TargetType, &l.TargetID, &l.UserID, &createdAt); err == nil {
			// Le Payload Go attend une string pour la date
			l.CreatedAt = createdAt.UTC().Format(time.RFC3339)
			likes = append(likes, l)
		}
	}

	if err := rows.Err(); err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible d'itérer sur les likes.",
			err,
		)
	}

	return likes, nil
}

// FuncLoadTargetLikeUserIDs charge uniquement les user_id ayant liké une cible en 1 requête SQL minimale
// (pour la réhydratation du SET d'idempotence L1 sans parser created_at ni instancier LikePayload).
func FuncLoadTargetLikeUserIDs(ctx context.Context, targetType int, targetID int64, limit int64) ([]int64, error) {
	if postgres.ReadDB() == nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Le service de base de données est momentanément indisponible.",
			numan_error.New("PostgreSQL connection 'PostgresDB' is not initialized"),
		)
	}

	const query = `SELECT user_id FROM content.likes WHERE target_type = $1 AND target_id = $2 ORDER BY created_at DESC LIMIT $3`
	rows, err := postgres.ReadDB().QueryContext(ctx, query, targetType, targetID, limit)
	if err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de charger les identifiants des likes.",
			err,
		)
	}
	defer func() {
		if errClose := rows.Close(); errClose != nil {
			numan_log.Warn(ctx).Dep(numan_log.DepPostgres).Operation("func_load_target_like_user_ids").Err(errClose).Msg("postgres_rows_close_failed")
		}
	}()

	userIDs := make([]int64, 0, min(limit, 256))
	for rows.Next() {
		var uid int64
		if errScan := rows.Scan(&uid); errScan == nil && uid > 0 {
			userIDs = append(userIDs, uid)
		}
	}
	if errErr := rows.Err(); errErr != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible d'itérer sur les identifiants des likes.",
			errErr,
		)
	}
	return userIDs, nil
}
