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

// FuncGetMember récupère l'intégralité d'un membre depuis L3
func FuncGetMember(ctx context.Context, convID int64, userID int64) (member_models.MemberPayload, error) {
	db := postgres.ReadDB()
	if db == nil {
		return member_models.MemberPayload{}, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Le service de base de données est momentanément indisponible.",
			numan_error.New("PostgreSQL connection 'PostgresDB' is not initialized"),
		)
	}

	query := `SELECT id, conversation_id, user_id, role, settings, joined_at, unread_count, frozen_message_id, last_read_message_id, created_at, updated_at FROM messaging.func_get_member($1, $2)`

	var m member_models.MemberPayload
	var frozenID sql.NullInt64
	var lastID sql.NullInt64
	var settingsRaw sql.NullString

	err := db.QueryRowContext(ctx, query, convID, userID).Scan(
		&m.ID, &m.ConversationID, &m.UserID, &m.Role, &settingsRaw, &m.JoinedAt, &m.UnreadCount, &frozenID, &lastID, &m.CreatedAt, &m.UpdatedAt,
	)

	if err != nil {
		if numan_error.Is(err, sql.ErrNoRows) {
			return member_models.MemberPayload{}, numan_error.NewNotFound(
				numan_error.CodeNotFound,
				"Membre introuvable.",
				numan_error.Errorf("member (%d, %d) was not found in PostgreSQL (L3)", convID, userID),
			)
		}
		return member_models.MemberPayload{}, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de récupérer les informations du membre.",
			err,
		)
	}

	if frozenID.Valid {
		m.FrozenMessageID = frozenID.Int64
	}
	if lastID.Valid {
		m.LastReadMessageID = lastID.Int64
	}

	// PARSING DU JSONB
	if settingsRaw.Valid && settingsRaw.String != "" && settingsRaw.String != "{}" {
		if err := json.Unmarshal([]byte(settingsRaw.String), &m.Settings); err != nil {
			return member_models.MemberPayload{}, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Impossible de désérialiser les paramètres du membre.",
				err,
			)
		}
	}

	return m, nil
}

// FuncGetMembersBatchForUser récupère en 1 requête PostgreSQL (ANY($2)) les entrées membre d'un utilisateur
// pour un lot de conversations, avec la même sémantique de Smart Re-Count que messaging.func_get_member.
func FuncGetMembersBatchForUser(ctx context.Context, userID int64, convIDs []int64) (map[int64]member_models.MemberPayload, error) {
	if len(convIDs) == 0 {
		return map[int64]member_models.MemberPayload{}, nil
	}
	if len(convIDs) == 1 {
		m, err := FuncGetMember(ctx, convIDs[0], userID)
		if err != nil {
			if appErr, ok := numan_error.AsAppError(err); ok && appErr.HTTPStatus == http.StatusNotFound {
				return map[int64]member_models.MemberPayload{}, nil
			}
			return nil, err
		}
		return map[int64]member_models.MemberPayload{m.ConversationID: m}, nil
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

	const query = `
		SELECT m.id, m.conversation_id, m.user_id, m.role, m.settings, m.joined_at,
		       m.unread_count, m.frozen_message_id, m.last_read_message_id, m.created_at, m.updated_at
		FROM messaging.members m
		WHERE m.user_id = $1 AND m.conversation_id = ANY($2)`

	rows, err := db.QueryContext(ctx, query, userID, pq.Array(convIDs))
	if err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de récupérer les informations des membres en lot.",
			err,
		)
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil {
			numan_log.Warn(ctx).Dep(numan_log.DepPostgres).Operation("func_get_members_batch_for_user").Err(closeErr).Msg("postgres_rows_close_failed")
		}
	}()

	out := make(map[int64]member_models.MemberPayload, len(convIDs))
	for rows.Next() {
		var m member_models.MemberPayload
		var frozenID sql.NullInt64
		var lastID sql.NullInt64
		var settingsRaw sql.NullString

		if errScan := rows.Scan(
			&m.ID, &m.ConversationID, &m.UserID, &m.Role, &settingsRaw, &m.JoinedAt, &m.UnreadCount, &frozenID, &lastID, &m.CreatedAt, &m.UpdatedAt,
		); errScan != nil {
			return nil, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Impossible de scanner les données du membre.",
				errScan,
			)
		}
		if frozenID.Valid {
			m.FrozenMessageID = frozenID.Int64
		}
		if lastID.Valid {
			m.LastReadMessageID = lastID.Int64
		}
		if settingsRaw.Valid && settingsRaw.String != "" && settingsRaw.String != "{}" {
			if errUn := json.Unmarshal([]byte(settingsRaw.String), &m.Settings); errUn != nil {
				return nil, numan_error.NewAppError(
					http.StatusInternalServerError,
					numan_error.CodeDatabaseError,
					"Impossible de désérialiser les paramètres du membre.",
					errUn,
				)
			}
		}
		out[m.ConversationID] = m
	}
	if errIter := rows.Err(); errIter != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible d'itérer sur les membres en lot.",
			errIter,
		)
	}
	return out, nil
}
