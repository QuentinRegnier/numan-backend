package mongo

import (
	"context"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/sync_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo/options"
)

// MongoLoadInteractionEventsRange lit une plage triée par révision croissante depuis L2 MongoDB (NL-7).
// Ne garantit PAS la complétude : l'appelant DOIT vérifier la continuité exacte des révisions.
func MongoLoadInteractionEventsRange(ctx context.Context, userID, afterRev, toRev int64, limit int64) ([]sync_models.InteractionEvent, error) {
	if InteractionEvents == nil || InteractionEvents.DB == nil {
		return nil, nil
	}
	if limit <= 0 {
		limit = int64(variables.InteractionDeltaDefaultPageSize)
	}
	revFilter := bson.M{"$gt": afterRev}
	if toRev > 0 {
		revFilter["$lte"] = toRev
	}
	filter := bson.M{
		"user_id": userID,
		"rev":     revFilter,
	}
	opts := options.Find().
		SetSort(bson.D{{Key: "rev", Value: 1}}).
		SetLimit(limit)

	cur, err := InteractionEvents.DB.Collection(InteractionEvents.Name).Find(ctx, filter, opts)
	if err != nil {
		return nil, err
	}
	defer func() { _ = cur.Close(ctx) }()

	var out []sync_models.InteractionEvent
	for cur.Next(ctx) {
		var doc struct {
			UserID           int64     `bson:"user_id"`
			Rev              int64     `bson:"rev"`
			Op               int16     `bson:"op"`
			PostID           int64     `bson:"post_id"`
			OccurredAtMs     int64     `bson:"occurred_at_ms"`
			OccurredAt       time.Time `bson:"occurred_at"`
			ClientMutationID string    `bson:"client_mutation_id"`
		}
		if errDec := cur.Decode(&doc); errDec != nil {
			return nil, errDec
		}
		out = append(out, sync_models.InteractionEvent{
			UserID:           doc.UserID,
			Rev:              doc.Rev,
			Op:               variables.InteractionOpName(doc.Op),
			OpCode:           doc.Op,
			PostID:           doc.PostID,
			OccurredAtMs:     doc.OccurredAtMs,
			ClientMutationID: doc.ClientMutationID,
		})
	}
	return out, cur.Err()
}
