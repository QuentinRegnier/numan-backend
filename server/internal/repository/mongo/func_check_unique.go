package mongo

import (
	"context"
	"net/http"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"go.mongodb.org/mongo-driver/bson"
	mongodrv "go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

func MongoCheckUnique(ctx context.Context, entity redis.EntityType, field string, value any) (bool, error) {
	collection, err := redis2Mongo(entity)
	if err != nil {
		// Error already wrapped by redis2Mongo; propagate it without wrapping again.
		return false, err
	}
	if collection == nil || collection.DB == nil {
		return false, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Le service de base de données est momentanément indisponible.",
			numan_error.New("MongoDB collection is not initialized"),
		)
	}

	reqCtx, cancel := contextWithDefaultTimeout(ctx)
	defer cancel()

	opts := options.FindOne().SetProjection(bson.D{{Key: "id", Value: 1}, {Key: "_id", Value: 0}})
	errFind := collection.DB.Collection(collection.Name).FindOne(reqCtx, bson.D{{Key: field, Value: value}}, opts).Err()
	if errFind != nil {
		if numan_error.Is(errFind, mongodrv.ErrNoDocuments) {
			return false, nil
		}
		return false, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de vérifier l'unicité de la ressource.",
			errFind,
		)
	}

	return true, nil
}
