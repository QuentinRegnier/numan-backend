package mongo

import (
	"context"
	"net/http"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/comment_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo/options"
)

// MongoLoadCommentsPaginated lit L2 en utilisant un Index Composé B-Tree ultra-rapide
func MongoLoadCommentsPaginated(ctx context.Context, postID int64, offset int64, limit int64) ([]comment_models.CommentPayload, error) {
	if Comments == nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Le service de base de données est momentanément indisponible.",
			numan_error.New("MongoDB collection 'Comments' is not initialized"),
		)
	}

	// Filtre de base
	filter := bson.M{
		"post_id":    postID,
		"visibility": bson.M{"$ne": -1}, // Ignore les Soft Deletes
	}

	// Tri : -1 pour DESC, 1 pour ASC
	sort := bson.D{
		{Key: "score", Value: -1},
		{Key: "created_at", Value: 1},
	}

	// Fast-path : décodage BSON direct sans map[string]any ni pkg.ToStruct.
	if Comments.DB != nil {
		opts := options.Find().SetSort(sort).SetSkip(offset).SetLimit(limit)
		cursor, err := Comments.DB.Collection(Comments.Name).Find(ctx, filter, opts)
		if err != nil {
			return nil, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Impossible de charger les commentaires.",
				err,
			)
		}
		defer func() {
			if closeErr := cursor.Close(ctx); closeErr != nil {
				numan_log.Warn(ctx).Dep(numan_log.DepMongo).Collection(Comments.Name).Operation("load_comments_paginated").Err(closeErr).Msg("mongo_cursor_close_failed")
			}
		}()

		comments := make([]comment_models.CommentPayload, 0, limit)
		for cursor.Next(ctx) {
			var cm comment_models.CommentPayload
			if err := decodeCommentPayloadFast(cursor.Current, &cm); err != nil {
				return nil, numan_error.NewAppError(
					http.StatusInternalServerError,
					numan_error.CodeDatabaseError,
					"Impossible de traiter les commentaires.",
					err,
				)
			}
			comments = append(comments, cm)
		}
		if err := cursor.Err(); err != nil {
			return nil, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Impossible de traiter les commentaires.",
				err,
			)
		}
		return comments, nil
	}

	docs, err := Comments.GetPaginatedContext(ctx, filter, sort, offset, limit)
	if err != nil {
		// Error already wrapped by Collection.GetPaginated; propagate it without wrapping again.
		return nil, err
	}

	comments := make([]comment_models.CommentPayload, 0, len(docs))
	for _, doc := range docs {
		var c comment_models.CommentPayload
		if err := pkg.ToStruct(doc, &c); err != nil {
			return nil, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Impossible de traiter les commentaires.",
				err,
			)
		}
		comments = append(comments, c)
	}
	return comments, nil
}
