package mongo

import (
	"context"
	"net/http"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/repost_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo/options"
)

// MongoGetRepostByID recherche une republication active par son identifiant dans le cache L2 MongoDB.
func MongoGetRepostByID(ctx context.Context, repostID int64) (repost_models.RepostPayload, error) {
	if Reposts == nil || Reposts.DB == nil {
		return repost_models.RepostPayload{}, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Le cache secondaire MongoDB des republications n'est pas initialisé.",
			numan_error.New("mongo.Reposts collection is nil"),
		)
	}
	docs, err := Reposts.GetContext(ctx, bson.M{"id": repostID, "deleted_at": bson.M{"$exists": false}}, nil)
	if err != nil {
		return repost_models.RepostPayload{}, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Erreur lors de la lecture de la republication dans le cache secondaire.",
			err,
		)
	}
	if len(docs) == 0 {
		return repost_models.RepostPayload{}, numan_error.NewNotFound(
			numan_error.CodeNotFound,
			"Republication introuvable dans le cache secondaire.",
			nil,
		)
	}
	var payload repost_models.RepostPayload
	if err := pkg.ToStruct(docs[0], &payload); err != nil {
		return repost_models.RepostPayload{}, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Erreur de décodage de la republication.",
			err,
		)
	}
	return payload, nil
}

// MongoGetUserRepostForPost vérifie si un utilisateur a déjà republié une publication donnée dans L2 MongoDB.
func MongoGetUserRepostForPost(ctx context.Context, userID, originalPostID int64) (repost_models.RepostPayload, error) {
	if Reposts == nil || Reposts.DB == nil {
		return repost_models.RepostPayload{}, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Le cache secondaire MongoDB des republications n'est pas initialisé.",
			numan_error.New("mongo.Reposts collection is nil"),
		)
	}
	docs, err := Reposts.GetContext(ctx, bson.M{
		"user_id":          userID,
		"original_post_id": originalPostID,
		"deleted_at":       bson.M{"$exists": false},
	}, nil)
	if err != nil {
		return repost_models.RepostPayload{}, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Erreur lors de la vérification de republication dans le cache secondaire.",
			err,
		)
	}
	if len(docs) == 0 {
		return repost_models.RepostPayload{}, numan_error.NewNotFound(
			numan_error.CodeNotFound,
			"Aucune republication trouvée pour cet utilisateur et cette publication.",
			nil,
		)
	}
	var payload repost_models.RepostPayload
	if err := pkg.ToStruct(docs[0], &payload); err != nil {
		return repost_models.RepostPayload{}, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Erreur de décodage de la republication.",
			err,
		)
	}
	return payload, nil
}

// MongoLoadUserReposts charge les republications actives d'un utilisateur triées par date décroissante.
func MongoLoadUserReposts(ctx context.Context, userID int64, limit, offset int64) ([]repost_models.RepostPayload, error) {
	if Reposts == nil || Reposts.DB == nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Le cache secondaire MongoDB des republications n'est pas initialisé.",
			numan_error.New("mongo.Reposts collection is nil"),
		)
	}
	filter := bson.M{
		"user_id":    userID,
		"deleted_at": bson.M{"$exists": false},
	}
	sortOpts := map[string]any{"created_at": -1}
	docs, err := Reposts.GetPaginatedContext(ctx, filter, sortOpts, offset, limit)
	if err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de récupérer les republications de l'utilisateur dans le cache secondaire.",
			err,
		)
	}
	result := make([]repost_models.RepostPayload, 0, len(docs))
	for _, doc := range docs {
		var item repost_models.RepostPayload
		if err := pkg.ToStruct(doc, &item); err == nil && item.ID > 0 {
			result = append(result, item)
		}
	}
	return result, nil
}

// MongoLoadPostReposters charge la liste des user_id ayant republié un post (pour réhydratation L1).
func MongoLoadPostReposters(ctx context.Context, originalPostID int64, limit int64) ([]int64, error) {
	if Reposts == nil || Reposts.DB == nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Le cache secondaire MongoDB des republications n'est pas initialisé.",
			numan_error.New("mongo.Reposts collection is nil"),
		)
	}
	queryCtx, cancel := contextWithDefaultTimeout(ctx)
	defer cancel()

	findOpts := options.Find().
		SetSort(bson.D{{Key: "created_at", Value: -1}}).
		SetProjection(bson.M{"user_id": 1})
	if limit > 0 {
		findOpts.SetLimit(limit)
	}
	cursor, err := Reposts.DB.Collection(Reposts.Name).Find(queryCtx, bson.M{
		"original_post_id": originalPostID,
		"deleted_at":       bson.M{"$exists": false},
	}, findOpts)
	if err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de charger les auteurs de republication depuis MongoDB.",
			err,
		)
	}
	defer func() { _ = cursor.Close(queryCtx) }()

	var userIDs []int64
	for cursor.Next(queryCtx) {
		var row struct {
			UserID int64 `bson:"user_id"`
		}
		if err := cursor.Decode(&row); err == nil && row.UserID > 0 {
			userIDs = append(userIDs, row.UserID)
		}
	}
	return userIDs, nil
}

// MongoHasUserReposted vérifie de manière exacte en L2 si un utilisateur a republié un post donné.
func MongoHasUserReposted(ctx context.Context, originalPostID, userID int64) (bool, error) {
	_, err := MongoGetUserRepostForPost(ctx, userID, originalPostID)
	if err != nil {
		if appErr, ok := numan_error.AsAppError(err); ok && appErr.Code == numan_error.CodeNotFound {
			return false, nil
		}
		return false, err
	}
	return true, nil
}
