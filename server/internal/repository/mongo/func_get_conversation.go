package mongo

import (
	"context"
	"net/http"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/conversation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"go.mongodb.org/mongo-driver/bson"
	mongodrv "go.mongodb.org/mongo-driver/mongo"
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

	// Fast-path : décodage BSON direct sans map[string]any ni pkg.ToStruct.
	if Conversations.DB != nil {
		reqCtx, cancel := contextWithDefaultTimeout(ctx)
		defer cancel()

		var conv conversation_models.ConversationPayload
		if err := Conversations.DB.Collection(Conversations.Name).FindOne(reqCtx, bson.M{"id": convID}).Decode(&conv); err != nil {
			if numan_error.Is(err, mongodrv.ErrNoDocuments) {
				return conversation_models.ConversationPayload{}, numan_error.NewNotFound(
					numan_error.CodeNotFound,
					"Conversation introuvable (Storage L2).",
					numan_error.Errorf("conversation %d was not found in Warm Storage (L2)", convID),
				)
			}
			return conversation_models.ConversationPayload{}, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Impossible de charger les données de la conversation.",
				err,
			)
		}
		return conv, nil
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

// MongoGetConversationsBatch récupère un lot de conversations en 1 requête MongoDB ($in) depuis L2.
func MongoGetConversationsBatch(ctx context.Context, convIDs []int64) (map[int64]conversation_models.ConversationPayload, error) {
	if len(convIDs) == 0 {
		return map[int64]conversation_models.ConversationPayload{}, nil
	}
	if len(convIDs) == 1 {
		c, err := MongoGetConversation(ctx, convIDs[0])
		if err != nil {
			if appErr, ok := numan_error.AsAppError(err); ok && appErr.HTTPStatus == http.StatusNotFound {
				return map[int64]conversation_models.ConversationPayload{}, nil
			}
			return nil, err
		}
		return map[int64]conversation_models.ConversationPayload{c.ID: c}, nil
	}

	if Conversations == nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Le service de base de données est momentanément indisponible.",
			numan_error.New("MongoDB collection 'Conversations' is not initialized"),
		)
	}

	out := make(map[int64]conversation_models.ConversationPayload, len(convIDs))

	if Conversations.DB != nil {
		reqCtx, cancel := contextWithDefaultTimeout(ctx)
		defer cancel()

		filter := bson.D{{Key: "id", Value: bson.D{{Key: "$in", Value: convIDs}}}}
		cur, err := Conversations.DB.Collection(Conversations.Name).Find(reqCtx, filter)
		if err != nil {
			return nil, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Impossible de charger les données des conversations en lot.",
				err,
			)
		}
		defer func() { _ = cur.Close(reqCtx) }()

		for cur.Next(reqCtx) {
			var conv conversation_models.ConversationPayload
			if errDec := cur.Decode(&conv); errDec != nil {
				return nil, numan_error.NewAppError(
					http.StatusInternalServerError,
					numan_error.CodeDatabaseError,
					"Impossible de décoder les données de la conversation.",
					errDec,
				)
			}
			out[conv.ID] = conv
		}
		if errCur := cur.Err(); errCur != nil {
			return nil, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Impossible d'itérer sur les conversations en lot.",
				errCur,
			)
		}
		return out, nil
	}

	filter := map[string]any{"id": map[string]any{"$in": convIDs}}
	docs, err := Conversations.GetContext(ctx, filter, nil)
	if err != nil {
		return nil, err
	}
	for _, doc := range docs {
		var conv conversation_models.ConversationPayload
		if errConv := pkg.ToStruct(doc, &conv); errConv != nil {
			return nil, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Impossible de charger les données de la conversation.",
				errConv,
			)
		}
		out[conv.ID] = conv
	}
	return out, nil
}
