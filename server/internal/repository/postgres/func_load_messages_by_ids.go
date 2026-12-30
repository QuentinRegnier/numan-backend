package postgres

import (
	"context"
	"net/http"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/message_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/postgres"
	json "github.com/goccy/go-json"
	"github.com/lib/pq"
)

// FuncLoadMessagesByIDs est le fallback L3 d'hydratation
func FuncLoadMessagesByIDs(ctx context.Context, messageIDs []int64) ([]message_models.MessagePayload, error) {
	if postgres.ReadDB() == nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Le service de base de données est momentanément indisponible.",
			numan_error.New("PostgreSQL connection 'PostgresDB' is not initialized"),
		)
	}

	query := `SELECT id, conversation_id, sender_id, message_type, visibility, content, attachments, allow_new_reactions, created_at, updated_at FROM messaging.func_load_messages_by_ids($1)`
	rows, err := postgres.ReadDB().QueryContext(ctx, query, pq.Array(messageIDs))
	if err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de charger les messages par identifiants.",
			err,
		)
	}
	defer func() {
		if err := rows.Close(); err != nil {
			numan_log.Warn(ctx).Dep(numan_log.DepPostgres).Operation("func_load_messages_by_ids").Err(err).Msg("postgres_rows_close_failed")
		}
	}()

	messages := make([]message_models.MessagePayload, 0, len(messageIDs))
	for rows.Next() {
		var m message_models.MessagePayload
		var attachBytes []byte
		if err := rows.Scan(&m.ID, &m.ConversationID, &m.SenderID, &m.MessageType, &m.Visibility, &m.Content, &attachBytes, &m.AllowNewReactions, &m.CreatedAt, &m.UpdatedAt); err == nil {
			if len(attachBytes) > 0 && string(attachBytes) != "null" {
				var att map[string]any
				if errAtt := json.Unmarshal(attachBytes, &att); errAtt == nil {
					m.Attachments = att
				}
			}
			messages = append(messages, m)
		}
	}

	if err := rows.Err(); err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible d'itérer sur les messages.",
			err,
		)
	}

	return messages, nil
}
