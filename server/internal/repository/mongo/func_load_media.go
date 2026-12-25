package mongo

import (
	"context"
	"net/http"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/media_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"go.mongodb.org/mongo-driver/bson"
)

func MongoLoadMedia(mediaIDs []int64) ([]media_models.MediaPayload, error) {
	if Media == nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Le service de base de données est momentanément indisponible.",
			numan_error.New("MongoDB collection 'Media' is not initialized"),
		)
	}

	if len(mediaIDs) == 0 {
		return []media_models.MediaPayload{}, nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// On filtre sur visibility = 1 (MediaVisibilityPublic) pour ignorer les médias supprimés ou en quarantaine
	filter := bson.D{
		{Key: "id", Value: bson.D{{Key: "$in", Value: mediaIDs}}},
		{Key: "visibility", Value: variables.MediaVisibilityPublic},
	}

	cursor, err := Media.DB.Collection(Media.Name).Find(ctx, filter)
	if err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de charger les médias.",
			err,
		)
	}
	defer func() {
		if closeErr := cursor.Close(ctx); closeErr != nil {
			numan_log.Warn(ctx).Dep(numan_log.DepMongo).Collection(Media.Name).Operation("load_media").Err(closeErr).Msg("mongo_cursor_close_failed")
		}
	}()

	results := make([]media_models.MediaPayload, 0, len(mediaIDs))
	for cursor.Next(ctx) {
		var m media_models.MediaPayload
		if err := decodeMediaPayloadFast(cursor.Current, &m); err != nil {
			return nil, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Impossible d'extraire les médias de la requête (Storage L2).",
				err,
			)
		}
		results = append(results, m)
	}
	if err = cursor.Err(); err != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible d'extraire les médias de la requête (Storage L2).",
			err,
		)
	}

	return results, nil
}
