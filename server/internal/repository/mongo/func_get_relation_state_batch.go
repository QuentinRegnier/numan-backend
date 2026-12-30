package mongo

import (
	"context"
	"net/http"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo/options"
)

type relationCallerStateDoc struct {
	CallerID int64 `bson:"caller_id"`
	State    int   `bson:"state"`
}

// MongoGetRelationStatesToTargetBatch récupère en 1 seule requête MongoDB ($in) les états relationnels
// d'un lot de callerIDs vers un même targetID (sens inverse de MongoGetRelationStatesBatch :
// correspond à HGET speed_cache:relations:default:{targetID} {callerID}).
// Seules les relations trouvées en L2 figurent dans la map retournée.
func MongoGetRelationStatesToTargetBatch(ctx context.Context, callerIDs []int64, targetID int64) (map[int64]int, error) {
	if Relations == nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Le service de base de données est momentanément indisponible.",
			numan_error.New("MongoDB collection 'Relations' is not initialized"),
		)
	}
	if len(callerIDs) == 0 {
		return map[int64]int{}, nil
	}

	if Relations.DB != nil {
		filter := bson.D{
			{Key: "target_id", Value: targetID},
			{Key: "caller_id", Value: bson.D{{Key: "$in", Value: callerIDs}}},
		}
		opts := options.Find().SetProjection(bson.D{
			{Key: "caller_id", Value: 1},
			{Key: "state", Value: 1},
			{Key: "_id", Value: 0},
		})
		cursor, err := Relations.DB.Collection(Relations.Name).Find(ctx, filter, opts)
		if err != nil {
			return nil, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Impossible de vérifier les états de relation en lot.",
				err,
			)
		}
		defer func() {
			if closeErr := cursor.Close(ctx); closeErr != nil {
				numan_log.Warn(ctx).Dep(numan_log.DepMongo).Collection(Relations.Name).Operation("get_relation_states_to_target_batch").Err(closeErr).Msg("mongo_cursor_close_failed")
			}
		}()

		var docs []relationCallerStateDoc
		if err := cursor.All(ctx, &docs); err != nil {
			return nil, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Impossible de lire les états de relation en lot.",
				err,
			)
		}
		out := make(map[int64]int, len(docs))
		for _, d := range docs {
			out[d.CallerID] = d.State
		}
		return out, nil
	}

	filter := map[string]any{
		"target_id": targetID,
		"caller_id": map[string]any{"$in": callerIDs},
	}
	docs, err := Relations.GetContext(ctx, filter, nil)
	if err != nil {
		return nil, err
	}
	out := make(map[int64]int, len(docs))
	for _, doc := range docs {
		var cid int64
		switch v := doc["caller_id"].(type) {
		case int64:
			cid = v
		case int32:
			cid = int64(v)
		case int:
			cid = int64(v)
		case float64:
			cid = int64(v)
		}
		if cid == 0 {
			continue
		}
		switch s := doc["state"].(type) {
		case int:
			out[cid] = s
		case int32:
			out[cid] = int(s)
		case int64:
			out[cid] = int(s)
		case float64:
			out[cid] = int(s)
		}
	}
	return out, nil
}
