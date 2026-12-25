package mongo

import (
	"context"
	"net/http"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo/options"
)

type relationStateDoc struct {
	TargetID int64 `bson:"target_id"`
	State    int   `bson:"state"`
}

// MongoGetRelationState vérifie l'état de la relation dans le stockage à froid Mongo.
func MongoGetRelationState(ctx context.Context, callerID int64, targetID int64) (int, error) {
	if Relations == nil {
		return 0, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Le service de base de données est momentanément indisponible.",
			numan_error.New("MongoDB collection 'Relations' is not initialized"),
		)
	}

	if Relations.DB != nil {
		filter := bson.D{
			{Key: "caller_id", Value: callerID},
			{Key: "target_id", Value: targetID},
		}
		opts := options.Find().
			SetLimit(1).
			SetProjection(bson.D{{Key: "state", Value: 1}, {Key: "_id", Value: 0}})
		cursor, err := Relations.DB.Collection(Relations.Name).Find(ctx, filter, opts)
		if err != nil {
			return 0, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Impossible de vérifier l'état de la relation.",
				err,
			)
		}
		defer func() {
			if closeErr := cursor.Close(ctx); closeErr != nil {
				numan_log.Warn(ctx).Dep(numan_log.DepMongo).Collection(Relations.Name).Operation("get_relation_state").Err(closeErr).Msg("mongo_cursor_close_failed")
			}
		}()

		if !cursor.Next(ctx) {
			if err := cursor.Err(); err != nil {
				return 0, numan_error.NewAppError(
					http.StatusInternalServerError,
					numan_error.CodeDatabaseError,
					"Impossible de lire l'état de la relation.",
					err,
				)
			}
			return 0, numan_error.NewNotFound(
				numan_error.CodeNotFound,
				"Relation introuvable dans mongo",
				numan_error.Errorf("relation between caller %d and target %d was not found in Warm Storage (L2)", callerID, targetID),
			)
		}
		var doc relationStateDoc
		if err := cursor.Decode(&doc); err != nil {
			return 0, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Format de relation invalide.",
				err,
			)
		}
		return doc.State, nil
	}

	// Filtre strict sur l'appelant et la cible
	filter := map[string]any{
		"caller_id": callerID,
		"target_id": targetID,
	}

	docs, err := Relations.GetPaginatedContext(ctx, filter, nil, 0, 1)
	if err != nil {
		// Error already wrapped by Collection.GetPaginated; propagate it without wrapping again.
		return 0, err
	}

	if len(docs) == 0 {
		return 0, numan_error.NewNotFound(
			numan_error.CodeNotFound,
			"Relation introuvable dans mongo",
			numan_error.Errorf("relation between caller %d and target %d was not found in Warm Storage (L2)", callerID, targetID),
		)
	}

	// Extraction robuste et défensive de l'entier "state" depuis le BSON générique
	if stateFloat, ok := docs[0]["state"].(float64); ok {
		return int(stateFloat), nil
	}
	if stateInt32, ok := docs[0]["state"].(int32); ok {
		return int(stateInt32), nil
	}
	if stateInt64, ok := docs[0]["state"].(int64); ok {
		return int(stateInt64), nil
	}
	if stateInt, ok := docs[0]["state"].(int); ok {
		return stateInt, nil
	}

	return 0, numan_error.NewAppError(
		http.StatusInternalServerError,
		numan_error.CodeDatabaseError,
		"Format de relation invalide.",
		numan_error.New("invalid 'state' format in MongoDB relations collection"),
	)
}

// MongoGetRelationStatesBatch récupère en 1 seule requête MongoDB ($in) les états relationnels
// de callerID vers un lot de targetIDs. Seules les relations trouvées en L2 figurent dans la map retournée.
func MongoGetRelationStatesBatch(ctx context.Context, callerID int64, targetIDs []int64) (map[int64]int, error) {
	if Relations == nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Le service de base de données est momentanément indisponible.",
			numan_error.New("MongoDB collection 'Relations' is not initialized"),
		)
	}
	if len(targetIDs) == 0 {
		return map[int64]int{}, nil
	}

	if Relations.DB != nil {
		filter := bson.D{
			{Key: "caller_id", Value: callerID},
			{Key: "target_id", Value: bson.D{{Key: "$in", Value: targetIDs}}},
		}
		opts := options.Find().SetProjection(bson.D{
			{Key: "target_id", Value: 1},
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
				numan_log.Warn(ctx).Dep(numan_log.DepMongo).Collection(Relations.Name).Operation("get_relation_states_batch").Err(closeErr).Msg("mongo_cursor_close_failed")
			}
		}()

		var docs []relationStateDoc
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
			out[d.TargetID] = d.State
		}
		return out, nil
	}

	filter := map[string]any{
		"caller_id": callerID,
		"target_id": map[string]any{"$in": targetIDs},
	}
	docs, err := Relations.GetContext(ctx, filter, nil)
	if err != nil {
		return nil, err
	}
	out := make(map[int64]int, len(docs))
	for _, doc := range docs {
		var tid int64
		switch v := doc["target_id"].(type) {
		case int64:
			tid = v
		case int32:
			tid = int64(v)
		case float64:
			tid = int64(v)
		}
		if tid == 0 {
			continue
		}
		switch s := doc["state"].(type) {
		case int:
			out[tid] = s
		case int32:
			out[tid] = int(s)
		case int64:
			out[tid] = int(s)
		case float64:
			out[tid] = int(s)
		}
	}
	return out, nil
}
