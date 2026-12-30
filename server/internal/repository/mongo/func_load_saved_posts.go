package mongo

import (
	"context"
	"net/http"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/saved_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo/options"
)

func MongoLoadSavedPosts(ctx context.Context, userID int64, limit int64, offset int64) ([]saved_models.SavedPayload, error) {
	if Saved == nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Le service de base de données est momentanément indisponible.",
			numan_error.New("MongoDB collection 'Saved' is not initialized"),
		)
	}

	filter := bson.D{{Key: "user_id", Value: userID}}
	sort := bson.D{{Key: "created_at", Value: -1}}

	// Fast-path : décodage BSON brut direct sans map[string]any, pkg.ToStruct ni réflexion StructCodec.
	if Saved.DB != nil {
		projection := bson.D{
			{Key: "id", Value: 1},
			{Key: "user_id", Value: 1},
			{Key: "post_id", Value: 1},
			{Key: "created_at", Value: 1},
			{Key: "_id", Value: 0},
		}
		opts := options.Find().SetSort(sort).SetSkip(offset).SetLimit(limit).SetProjection(projection)
		cursor, err := Saved.DB.Collection(Saved.Name).Find(ctx, filter, opts)
		if err != nil {
			return nil, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Impossible de charger les posts sauvegardés.",
				err,
			)
		}
		defer func() {
			if closeErr := cursor.Close(ctx); closeErr != nil {
				numan_log.Warn(ctx).Dep(numan_log.DepMongo).Collection(Saved.Name).Operation("load_saved_posts").Err(closeErr).Msg("mongo_cursor_close_failed")
			}
		}()

		capLimit := int(limit)
		if capLimit < 0 {
			capLimit = 0
		} else if capLimit > 100 {
			capLimit = 100
		}
		saveds := make([]saved_models.SavedPayload, 0, capLimit)
		for cursor.Next(ctx) {
			var s saved_models.SavedPayload
			if err := decodeSavedPayloadFast(cursor.Current, &s); err != nil {
				return nil, numan_error.NewAppError(
					http.StatusInternalServerError,
					numan_error.CodeDatabaseError,
					"Impossible de traiter les posts sauvegardés.",
					err,
				)
			}
			saveds = append(saveds, s)
		}
		if err := cursor.Err(); err != nil {
			return nil, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Impossible de traiter les posts sauvegardés.",
				err,
			)
		}
		return saveds, nil
	}

	docs, err := Saved.GetPaginatedContext(ctx, bson.M{"user_id": userID}, sort, offset, limit)
	if err != nil {
		// Error already wrapped by Collection.GetPaginated; propagate it without wrapping again.
		return nil, err
	}

	saveds := make([]saved_models.SavedPayload, 0, len(docs))
	for _, doc := range docs {
		var s saved_models.SavedPayload
		if err := pkg.ToStruct(doc, &s); err != nil {
			return nil, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Impossible de traiter les posts sauvegardés.",
				err,
			)
		}
		saveds = append(saveds, s)
	}
	return saveds, nil
}
