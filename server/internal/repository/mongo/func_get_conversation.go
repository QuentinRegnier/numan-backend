package mongo

import (
	"context"
	"net/http"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/conversation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
)

// MongoGetConversation récupère une conversation depuis le Warm Storage (L2).
func MongoGetConversation(ctx context.Context, convID int64) (conversation_models.ConversationPayload, error) {
	if Conversations == nil {
		return conversation_models.ConversationPayload{}, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Le service de base de données est momentanément indisponible.",
			numan_error.New("MongoDB collection 'Conversations' is not initialized"),
		)
	}

	filter := map[string]any{"id": convID}
	docs, err := Conversations.GetContext(ctx, filter, nil)
	if err != nil {
		// Error already wrapped by Collection.Get; propagate it without wrapping again.
		return conversation_models.ConversationPayload{}, err
	}

	if len(docs) == 0 {
		return conversation_models.ConversationPayload{}, numan_error.NewNotFound(
			numan_error.CodeNotFound,
			"Conversation introuvable (Storage L2).",
			numan_error.Errorf("conversation %d was not found in Warm Storage (L2)", convID),
		)
	}

	var conv conversation_models.ConversationPayload
	if err := pkg.ToStruct(docs[0], &conv); err != nil {
		return conversation_models.ConversationPayload{}, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de charger les données de la conversation.",
			err,
		)
	}

	return conv, nil
}
