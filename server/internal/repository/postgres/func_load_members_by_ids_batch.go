package postgres

import (
	"context"
	"database/sql"
	json "github.com/goccy/go-json"
	"net/http"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/member_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/postgres"
	"github.com/lib/pq"
)

// FuncLoadMembersByIDsBatch récupère en une seule requête PostgreSQL (ANY($2)) un lot de membres
// d'une conversation avec la même sémantique d'unread_count que messaging.func_get_member.
func FuncLoadMembersByIDsBatch(ctx context.Context, convID int64, userIDs []int64) (map[int64]member_models.MemberPayload, error) {
	if len(userIDs) == 0 {
		return map[int64]member_models.MemberPayload{}, nil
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

	query := `SELECT id, conversation_id, user_id, role, settings, joined_at, unread_count, frozen_message_id, last_read_message_id, created_at, updated_at FROM messaging.func_load_members_by_ids_batch($1, $2)`
	rows, err := db.QueryContext(ctx, query, convID, pq.Array(userIDs))
	if err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de récupérer les membres en lot.",
			err,
		)
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil {
			numan_log.Warn(ctx).Dep(numan_log.DepPostgres).Operation("func_load_members_by_ids_batch").Err(closeErr).Msg("postgres_rows_close_failed")
		}
	}()

	out := make(map[int64]member_models.MemberPayload, len(userIDs))
	for rows.Next() {
		var m member_models.MemberPayload
		var frozenID sql.NullInt64
		var lastID sql.NullInt64
		var settingsRaw sql.NullString

		if err := rows.Scan(
			&m.ID, &m.ConversationID, &m.UserID, &m.Role, &settingsRaw, &m.JoinedAt, &m.UnreadCount, &frozenID, &lastID, &m.CreatedAt, &m.UpdatedAt,
		); err != nil {
			return nil, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Impossible de scanner les données du membre.",
				err,
			)
		}
		if frozenID.Valid {
			m.FrozenMessageID = frozenID.Int64
		}
		if lastID.Valid {
			m.LastReadMessageID = lastID.Int64
		}
		if settingsRaw.Valid && settingsRaw.String != "" && settingsRaw.String != "{}" {
			if err := json.Unmarshal([]byte(settingsRaw.String), &m.Settings); err != nil {
				return nil, numan_error.NewAppError(
					http.StatusInternalServerError,
					numan_error.CodeDatabaseError,
					"Impossible de désérialiser les paramètres du membre.",
					err,
				)
			}
		}
		out[m.UserID] = m
	}
	if err := rows.Err(); err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible d'itérer sur les membres.",
			err,
		)
	}
	return out, nil
}
