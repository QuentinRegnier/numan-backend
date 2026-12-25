package mongo

import (
	"context"
	"net/http"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/message_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"go.mongodb.org/mongo-driver/bson"
)

type mongoMessageDoc struct {
	Attachments       map[string]any `bson:"attachments"`
	Content           string         `bson:"content"`
	ID                int64          `bson:"id"`
	ConversationID    int64          `bson:"conversation_id"`
	SenderID          int64          `bson:"sender_id"`
	MessageType       int            `bson:"message_type"`
	CreatedAt         int64          `bson:"created_at"`
	UpdatedAt         int64          `bson:"updated_at"`
	Visibility        bool           `bson:"visibility"`
	AllowNewReactions *bool          `bson:"allow_new_reactions"`
}

// MongoLoadMessagesByIDs est le fallback L2 d'hydratation
func MongoLoadMessagesByIDs(ctx context.Context, messageIDs []int64) ([]message_models.MessagePayload, error) {
	if Messages == nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Le service de base de données est momentanément indisponible.",
			numan_error.New("MongoDB collection 'Messages' is not initialized"),
		)
	}

	if len(messageIDs) == 0 {
		return []message_models.MessagePayload{}, nil
	}

	// Fast-path : décodage BSON direct sans map[string]any ni pkg.ToStruct.
	if Messages.DB != nil {
		filter := bson.D{{Key: "id", Value: bson.D{{Key: "$in", Value: messageIDs}}}}
		cursor, err := Messages.DB.Collection(Messages.Name).Find(ctx, filter)
		if err != nil {
			return nil, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Impossible de récupérer les messages.",
				err,
			)
		}
		defer func() {
			if closeErr := cursor.Close(ctx); closeErr != nil {
				numan_log.Warn(ctx).Dep(numan_log.DepMongo).Collection(Messages.Name).Operation("load_messages_by_ids").Err(closeErr).Msg("mongo_cursor_close_failed")
			}
		}()

		rawDocs := make([]mongoMessageDoc, 0, len(messageIDs))
		if err := cursor.All(ctx, &rawDocs); err != nil {
			return nil, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Impossible de traiter les messages.",
				err,
			)
		}

		messages := make([]message_models.MessagePayload, len(rawDocs))
		for i, d := range rawDocs {
			allow := variables.ShouldAllowNewReactions(d.MessageType)
			if d.AllowNewReactions != nil {
				allow = *d.AllowNewReactions
			}
			messages[i] = message_models.MessagePayload{
				Attachments:       d.Attachments,
				Content:           d.Content,
				ID:                d.ID,
				ConversationID:    d.ConversationID,
				SenderID:          d.SenderID,
				MessageType:       d.MessageType,
				CreatedAt:         d.CreatedAt,
				UpdatedAt:         d.UpdatedAt,
				Visibility:        d.Visibility,
				AllowNewReactions: allow,
			}
		}
		return messages, nil
	}

	filter := map[string]any{"id": map[string]any{"$in": messageIDs}}
	docs, err := Messages.GetContext(ctx, filter, nil)
	if err != nil {
		// Error already wrapped by Collection.Get; propagate it without wrapping again.
		return nil, err
	}

	messages := make([]message_models.MessagePayload, 0, len(docs))
	for _, doc := range docs {
		var m message_models.MessagePayload
		if err := pkg.ToStruct(doc, &m); err != nil {
			return nil, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Impossible de traiter les messages.",
				err,
			)
		}
		if _, exists := doc["allow_new_reactions"]; !exists {
			m.AllowNewReactions = variables.ShouldAllowNewReactions(m.MessageType)
		}
		messages = append(messages, m)
	}
	return messages, nil
}
