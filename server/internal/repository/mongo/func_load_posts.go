package mongo

import (
	"context"
	"net/http"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/post_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"go.mongodb.org/mongo-driver/bson"
)

// MongoLoadPosts récupère une liste de posts en fonction de leurs IDs (Niveau 2 Fallback)
func MongoLoadPosts(ctx context.Context, ids []int64) ([]post_models.PostPayload, error) {
	if Posts == nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Le service de base de données est momentanément indisponible.",
			numan_error.New("MongoDB collection 'Posts' is not initialized"),
		)
	}

	if len(ids) == 0 {
		return []post_models.PostPayload{}, nil
	}

	// Fast-path : décodage BSON brut direct sans map[string]any, pkg.ToStruct ni réflexion StructCodec.
	if Posts.DB != nil {
		cursor, err := Posts.DB.Collection(Posts.Name).Find(ctx, bson.D{{Key: "id", Value: bson.D{{Key: "$in", Value: ids}}}})
		if err != nil {
			return nil, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Impossible de récupérer les posts.",
				err,
			)
		}
		defer func() {
			if closeErr := cursor.Close(ctx); closeErr != nil {
				numan_log.Warn(ctx).Dep(numan_log.DepMongo).Collection(Posts.Name).Operation("load_posts").Err(closeErr).Msg("mongo_cursor_close_failed")
			}
		}()

		posts := make([]post_models.PostPayload, 0, len(ids))
		for cursor.Next(ctx) {
			var p post_models.PostPayload
			if err := decodePostPayloadFast(cursor.Current, &p); err != nil {
				return nil, numan_error.NewAppError(
					http.StatusInternalServerError,
					numan_error.CodeDatabaseError,
					"Impossible de traiter les posts.",
					err,
				)
			}
			posts = append(posts, p)
		}
		if err := cursor.Err(); err != nil {
			return nil, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Impossible de traiter les posts.",
				err,
			)
		}
		return posts, nil
	}

	filter := bson.M{
		"id": bson.M{"$in": ids},
	}

	docs, err := Posts.GetContext(ctx, filter, nil)
	if err != nil {
		// Error already wrapped by Collection.Get; propagate it without wrapping again.
		return nil, err
	}

	posts := make([]post_models.PostPayload, 0, len(docs))
	for _, doc := range docs {
		var p post_models.PostPayload
		if err := pkg.ToStruct(doc, &p); err != nil {
			return nil, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Impossible de traiter les posts.",
				err,
			)
		}
		posts = append(posts, p)
	}

	return posts, nil
}
