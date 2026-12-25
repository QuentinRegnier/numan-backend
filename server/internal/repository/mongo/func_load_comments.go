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

// MongoLoadComments charge une liste de commentaires depuis MongoDB via leurs IDs (Snowflake)
func MongoLoadComments(c context.Context, commentIDs []int64) ([]comment_models.CommentPayload, error) {
	if Comments == nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Le service de base de données est momentanément indisponible.",
			numan_error.New("MongoDB collection 'Comments' is not initialized"),
		)
	}

	if len(commentIDs) == 0 {
		return []comment_models.CommentPayload{}, nil
	}

	// Requête stricte avec l'opérateur $in
	filter := bson.M{"id": bson.M{"$in": commentIDs}}

	// Fast-path : décodage BSON direct sans map[string]any ni pkg.ToStruct.
	if Comments.DB != nil {
		opts := options.Find().SetLimit(int64(len(commentIDs)))
		cursor, err := Comments.DB.Collection(Comments.Name).Find(c, filter, opts)
		if err != nil {
			return nil, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Impossible de récupérer les commentaires.",
				err,
			)
		}
		defer func() {
			if closeErr := cursor.Close(c); closeErr != nil {
				numan_log.Warn(c).Dep(numan_log.DepMongo).Collection(Comments.Name).Operation("load_comments").Err(closeErr).Msg("mongo_cursor_close_failed")
			}
		}()

		comments := make([]comment_models.CommentPayload, 0, len(commentIDs))
		for cursor.Next(c) {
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

	// On récupère les documents bruts
	docs, err := Comments.GetPaginatedContext(c, filter, nil, 0, int64(len(commentIDs)))
	if err != nil {
		// Error already wrapped by Collection.GetPaginated; propagate it without wrapping again.
		return nil, err
	}

	// Conversion propre dans le type du domaine
	comments := make([]comment_models.CommentPayload, 0, len(docs))
	for _, doc := range docs {
		var comment comment_models.CommentPayload
		if err := pkg.ToStruct(doc, &comment); err != nil {
			return nil, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Impossible de traiter les commentaires.",
				err,
			)
		}
		comments = append(comments, comment)
	}

	return comments, nil
}
