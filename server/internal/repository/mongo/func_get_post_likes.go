package mongo

import (
	"context"
	"net/http"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo/options"
)

// MongoGetPostLikes interroge le stockage L2 pour la liste des likes.
func MongoGetPostLikes(ctx context.Context, postID int64, limit int64, offset int64) ([]int64, error) {
	if Likes == nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Le service de base de données est momentanément indisponible.",
			numan_error.New("MongoDB collection 'Likes' is not initialized"),
		)
	}

	// Fast-path : projection BSON minimale {user_id: 1} sans map[string]any.
	if Likes.DB != nil {
		filter := bson.D{
			{Key: "target_type", Value: 0},
			{Key: "target_id", Value: postID},
		}
		opts := options.Find().
			SetSort(bson.D{{Key: "created_at", Value: -1}}).
			SetSkip(offset).
			SetLimit(limit).
			SetProjection(bson.D{{Key: "user_id", Value: 1}, {Key: "_id", Value: 0}})
		cursor, err := Likes.DB.Collection(Likes.Name).Find(ctx, filter, opts)
		if err != nil {
			return nil, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Impossible de récupérer les likes de la publication.",
				err,
			)
		}
		defer func() {
			if closeErr := cursor.Close(ctx); closeErr != nil {
				numan_log.Warn(ctx).Dep(numan_log.DepMongo).Collection(Likes.Name).Operation("get_post_likes").Err(closeErr).Msg("mongo_cursor_close_failed")
			}
		}()

		userIDs := make([]int64, 0, limit)
		for cursor.Next(ctx) {
			rawVal := cursor.Current.Lookup("user_id")
			if uid, ok := rawVal.Int64OK(); ok && uid != 0 {
				userIDs = append(userIDs, uid)
			} else if uid32, ok := rawVal.Int32OK(); ok && uid32 != 0 {
				userIDs = append(userIDs, int64(uid32))
			} else if uidF, ok := rawVal.DoubleOK(); ok && uidF != 0 {
				userIDs = append(userIDs, int64(uidF))
			}
		}
		if err := cursor.Err(); err != nil {
			return nil, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Impossible de traiter les likes de la publication.",
				err,
			)
		}
		return userIDs, nil
	}

	// Cible explicitement les Posts (0) et l'ID
	filter := map[string]any{
		"target_type": 0,
		"target_id":   postID,
	}

	// On trie par date de création décroissante (les plus récents en premier)
	sort := map[string]any{"created_at": -1}

	docs, err := Likes.GetPaginatedContext(ctx, filter, sort, offset, limit)
	if err != nil {
		// Error already wrapped by Collection.GetPaginated; propagate it without wrapping again.
		return nil, err
	}

	userIDs := make([]int64, 0, len(docs))
	for _, doc := range docs {
		if uidFloat, ok := doc["user_id"].(float64); ok {
			userIDs = append(userIDs, int64(uidFloat))
		} else if uidInt64, ok := doc["user_id"].(int64); ok {
			userIDs = append(userIDs, uidInt64)
		} else if uidInt32, ok := doc["user_id"].(int32); ok {
			userIDs = append(userIDs, int64(uidInt32))
		}
	}

	return userIDs, nil
}
