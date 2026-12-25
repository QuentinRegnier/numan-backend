package mongo

import (
	"context"
	"net/http"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/message_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo/options"
)

var errMongoMessageReactionsNotInit = numan_error.NewAppError(
	http.StatusInternalServerError,
	numan_error.CodeDatabaseError,
	"Le service de base de données est momentanément indisponible.",
	numan_error.New("MongoDB collection 'MessageReactions' is not initialized"),
)

// MongoGetMessageReactionsPaginated lit la liste des réactions d'un message depuis le L2
func MongoGetMessageReactionsPaginated(ctx context.Context, messageID int64, limit int64, offset int64) ([]message_models.MessageReactionPayload, error) {
	if MessageReactions == nil {
		return nil, errMongoMessageReactionsNotInit
	}

	// Fast-path : décodage BSON direct sans map[string]any ni pkg.ToStruct.
	if MessageReactions.DB != nil {
		filter := bson.D{{Key: "message_id", Value: messageID}}
		opts := options.Find().
			SetSort(bson.D{{Key: "created_at", Value: -1}}).
			SetSkip(offset).
			SetLimit(limit)
		cursor, err := MessageReactions.DB.Collection(MessageReactions.Name).Find(ctx, filter, opts)
		if err != nil {
			return nil, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Impossible de charger les réactions du message.",
				err,
			)
		}
		defer func() {
			if closeErr := cursor.Close(ctx); closeErr != nil {
				numan_log.Warn(ctx).Dep(numan_log.DepMongo).Collection(MessageReactions.Name).Operation("get_message_reactions_paginated").Err(closeErr).Msg("mongo_cursor_close_failed")
			}
		}()

		reactions := make([]message_models.MessageReactionPayload, 0, limit)
		for cursor.Next(ctx) {
			var r message_models.MessageReactionPayload
			if err := decodeMessageReactionFast(cursor.Current, &r); err != nil {
				return nil, numan_error.NewAppError(
					http.StatusInternalServerError,
					numan_error.CodeDatabaseError,
					"Impossible de charger les réactions du message.",
					err,
				)
			}
			reactions = append(reactions, r)
		}
		if err := cursor.Err(); err != nil {
			return nil, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Impossible de charger les réactions du message.",
				err,
			)
		}
		return reactions, nil
	}

	filter := bson.M{"message_id": messageID}
	sortMap := map[string]any{"created_at": -1}

	docs, err := MessageReactions.GetPaginatedContext(ctx, filter, sortMap, offset, limit)
	if err != nil {
		// Error already wrapped by Collection.GetPaginated; propagate it without wrapping again.
		return nil, err
	}

	reactions := make([]message_models.MessageReactionPayload, 0, len(docs))
	for _, doc := range docs {
		var r message_models.MessageReactionPayload
		if err := pkg.ToStruct(doc, &r); err != nil {
			return nil, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Impossible de charger les réactions du message.",
				err,
			)
		}
		reactions = append(reactions, r)
	}
	return reactions, nil
}
