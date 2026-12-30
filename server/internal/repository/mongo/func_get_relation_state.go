package mongo

import (
	"context"
	"net/http"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo/options"
)

func decodeRelationStateRaw(raw bson.Raw) (state int, secondaryID int64, hasState bool, err error) {
	elems, err := raw.Elements()
	if err != nil {
		return 0, 0, false, err
	}
	var legacyTargetID int64
	for _, el := range elems {
		key := el.Key()
		val := el.Value()
		switch key {
		case "state":
			switch val.Type {
			case bson.TypeInt32:
				state = int(val.Int32())
				hasState = true
			case bson.TypeInt64:
				state = int(val.Int64())
				hasState = true
			case bson.TypeDouble:
				state = int(val.Double())
				hasState = true
			default:
				return 0, 0, false, numan_error.New("invalid 'state' format in MongoDB relations collection")
			}
		case "secondary_id":
			switch val.Type {
			case bson.TypeInt64:
				secondaryID = val.Int64()
			case bson.TypeInt32:
				secondaryID = int64(val.Int32())
			case bson.TypeDouble:
				secondaryID = int64(val.Double())
			}
		case "target_id":
			switch val.Type {
			case bson.TypeInt64:
				legacyTargetID = val.Int64()
			case bson.TypeInt32:
				legacyTargetID = int64(val.Int32())
			case bson.TypeDouble:
				legacyTargetID = int64(val.Double())
			}
		}
	}
	if secondaryID == 0 {
		secondaryID = legacyTargetID
	}
	return state, secondaryID, hasState, nil
}

// MongoGetRelationState vérifie l'état de la relation dans le stockage tiède MongoDB
// en interrogeant l'index composite {primary_id: 1, secondary_id: 1}.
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
			{Key: "primary_id", Value: callerID},
			{Key: "secondary_id", Value: targetID},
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
		state, _, hasState, err := decodeRelationStateRaw(cursor.Current)
		if err != nil || !hasState {
			if err == nil {
				err = numan_error.New("invalid 'state' format in MongoDB relations collection")
			}
			return 0, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Format de relation invalide.",
				err,
			)
		}
		return state, nil
	}

	// Filtre strict sur l'appelant et la cible (schéma auth.relations : primary_id / secondary_id)
	filter := map[string]any{
		"primary_id":   callerID,
		"secondary_id": targetID,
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

// MongoGetRelationStatesBatch récupère en 1 seule requête MongoDB ($in sur l'index {primary_id: 1, secondary_id: 1})
// les états relationnels de callerID vers un lot de targetIDs. Seules les relations trouvées en L2 figurent dans la map retournée.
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
			{Key: "primary_id", Value: callerID},
			{Key: "secondary_id", Value: bson.D{{Key: "$in", Value: targetIDs}}},
		}
		opts := options.Find().SetProjection(bson.D{
			{Key: "secondary_id", Value: 1},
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

		out := make(map[int64]int, len(targetIDs))
		for cursor.Next(ctx) {
			state, tid, hasState, errDec := decodeRelationStateRaw(cursor.Current)
			if errDec != nil {
				return nil, numan_error.NewAppError(
					http.StatusInternalServerError,
					numan_error.CodeDatabaseError,
					"Impossible de lire les états de relation en lot.",
					errDec,
				)
			}
			if tid != 0 && hasState {
				out[tid] = state
			}
		}
		if err := cursor.Err(); err != nil {
			return nil, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Impossible de lire les états de relation en lot.",
				err,
			)
		}
		return out, nil
	}

	filter := map[string]any{
		"primary_id":   callerID,
		"secondary_id": map[string]any{"$in": targetIDs},
	}
	docs, err := Relations.GetContext(ctx, filter, nil)
	if err != nil {
		return nil, err
	}
	out := make(map[int64]int, len(docs))
	for _, doc := range docs {
		var tid int64
		for _, field := range [2]string{"secondary_id", "target_id"} {
			switch v := doc[field].(type) {
			case int64:
				tid = v
			case int32:
				tid = int64(v)
			case float64:
				tid = int64(v)
			}
			if tid != 0 {
				break
			}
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
