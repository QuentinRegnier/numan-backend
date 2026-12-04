package mongo

import (
	"context"

	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"go.mongodb.org/mongo-driver/bson"
)

func MongoCheckUnique(ctx context.Context, entity redis.EntityType, field string, value any) (bool, error) {
	collection, err := redis2Mongo(entity)
	if err != nil {
		// Error already wrapped by redis2Mongo; propagate it without wrapping again.
		return false, err
	}

	filter := bson.M{field: value}
	projection := map[string]any{"id": 1}

	results, err := collection.GetContext(ctx, filter, projection)
	if err != nil {
		// Error already wrapped by Collection.Get; propagate it without wrapping again.
		return false, err
	}

	return len(results) > 0, nil
}
