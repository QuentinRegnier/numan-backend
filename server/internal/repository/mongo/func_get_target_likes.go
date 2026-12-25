package mongo

import (
	"context"
	"net/http"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo/options"
)

// MongoGetTargetLikes récupère les identifiants utilisateurs ayant liké une cible
// (post = 0, commentaire = 1) depuis le stockage L2 MongoDB (pour réhydratation L1).
func MongoGetTargetLikes(ctx context.Context, targetType int, targetID int64, limit int64) ([]int64, error) {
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
			{Key: "target_type", Value: targetType},
			{Key: "target_id", Value: targetID},
		}
		opts := options.Find().
			SetSort(bson.D{{Key: "created_at", Value: -1}}).
			SetProjection(bson.D{{Key: "user_id", Value: 1}, {Key: "_id", Value: 0}})
		if limit > 0 {
			opts.SetLimit(limit)
		}
		cursor, err := Likes.DB.Collection(Likes.Name).Find(ctx, filter, opts)
		if err != nil {
			return nil, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Impossible de récupérer les likes de la cible.",
				err,
			)
		}
		defer func() {
			if closeErr := cursor.Close(ctx); closeErr != nil {
				numan_log.Warn(ctx).Dep(numan_log.DepMongo).Collection(Likes.Name).Operation("get_target_likes").Err(closeErr).Msg("mongo_cursor_close_failed")
			}
		}()

		userIDs := make([]int64, 0, min(limit, 256))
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
				"Impossible de lire les likes de la cible.",
				err,
			)
		}
		return userIDs, nil
	}

	filter := map[string]any{
		"target_type": targetType,
		"target_id":   targetID,
	}
	sort := map[string]any{"created_at": -1}

	docs, err := Likes.GetPaginatedContext(ctx, filter, sort, 0, limit)
	if err != nil {
		// Error already wrapped by Collection.GetPaginated; propagate it without wrapping again.
		return nil, err
	}

	userIDs := make([]int64, 0, len(docs))
	for _, doc := range docs {
		switch v := doc["user_id"].(type) {
		case float64:
			userIDs = append(userIDs, int64(v))
		case int64:
			userIDs = append(userIDs, v)
		case int32:
			userIDs = append(userIDs, int64(v))
		}
	}

	return userIDs, nil
}

// MongoHasUserLiked vérifie en O(1) dans MongoDB L2 si un utilisateur a déjà liké une cible donnée.
func MongoHasUserLiked(ctx context.Context, targetType int, targetID int64, userID int64) (bool, error) {
	if Likes == nil {
		return false, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Le service de base de données est momentanément indisponible.",
			numan_error.New("MongoDB collection 'Likes' is not initialized"),
		)
	}

	if Likes.DB != nil {
		filter := bson.D{
			{Key: "target_type", Value: targetType},
			{Key: "target_id", Value: targetID},
			{Key: "user_id", Value: userID},
		}
		opts := options.Find().
			SetLimit(1).
			SetProjection(bson.D{{Key: "_id", Value: 1}})
		cursor, err := Likes.DB.Collection(Likes.Name).Find(ctx, filter, opts)
		if err != nil {
			return false, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Impossible de vérifier le like.",
				err,
			)
		}
		defer func() {
			if closeErr := cursor.Close(ctx); closeErr != nil {
				numan_log.Warn(ctx).Dep(numan_log.DepMongo).Collection(Likes.Name).Operation("has_user_liked").Err(closeErr).Msg("mongo_cursor_close_failed")
			}
		}()
		return cursor.Next(ctx), cursor.Err()
	}

	filter := map[string]any{
		"target_type": targetType,
		"target_id":   targetID,
		"user_id":     userID,
	}

	docs, err := Likes.GetPaginatedContext(ctx, filter, nil, 0, 1)
	if err != nil {
		// Error already wrapped by Collection.GetPaginated; propagate it without wrapping again.
		return false, err
	}

	return len(docs) > 0, nil
}
