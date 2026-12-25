package postgres

import (
	"context"
	"database/sql"
	json "github.com/goccy/go-json"
	"net/http"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/conversation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/postgres"
)

func FuncGetConversation(ctx context.Context, convID int64) (conversation_models.ConversationPayload, error) {
	if postgres.ReadDB() == nil {
		return conversation_models.ConversationPayload{}, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Le service de base de données est momentanément indisponible.",
			numan_error.New("PostgreSQL connection 'PostgresDB' is not initialized"),
		)
	}

	query := `SELECT messaging.func_get_conversation_json($1)`
	var c conversation_models.ConversationPayload
	var b []byte

	err := postgres.ReadDB().QueryRowContext(ctx, query, convID).Scan(&b)
	if err != nil {
		if numan_error.Is(err, sql.ErrNoRows) {
			return conversation_models.ConversationPayload{}, numan_error.NewNotFound(
				numan_error.CodeNotFound,
				"Conversation introuvable.",
				numan_error.Errorf("conversation %d was not found in PostgreSQL (L3)", convID),
			)
		}
		return conversation_models.ConversationPayload{}, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de récupérer la conversation.",
			err,
		)
	}

	if b == nil {
		return conversation_models.ConversationPayload{}, numan_error.NewNotFound(
			numan_error.CodeNotFound,
			"Conversation introuvable.",
			numan_error.Errorf("conversation %d was not found in PostgreSQL (L3)", convID),
		)
	}

	if err := json.Unmarshal(b, &c); err != nil {
		return conversation_models.ConversationPayload{}, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de désérialiser les données de la conversation.",
			err,
		)
	}

	return c, nil
}
