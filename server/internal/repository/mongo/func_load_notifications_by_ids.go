package mongo

import (
	"context"
	"net/http"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/notification_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo/options"
)

// MongoLoadNotificationsByIDs récupère un lot précis de notifications pour l'hydratation L1.
func MongoLoadNotificationsByIDs(c context.Context, ids []int64) ([]notification_models.NotificationPayload, error) {
	if Notifications == nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Le service de base de données est momentanément indisponible.",
			numan_error.New("MongoDB collection 'Notifications' is not initialized"),
		)
	}

	if len(ids) == 0 {
		return []notification_models.NotificationPayload{}, nil
	}

	// Fast-path : décodage BSON direct sans map[string]any ni pkg.ToStruct.
	if Notifications.DB != nil {
		reqCtx, cancel := contextWithDefaultTimeout(c)
		defer cancel()

		opts := options.Find().SetProjection(bson.D{
			{Key: "_id", Value: 0},
			{Key: "id", Value: 1},
			{Key: "user_id", Value: 1},
			{Key: "actor_id", Value: 1},
			{Key: "type", Value: 1},
			{Key: "target_id", Value: 1},
			{Key: "is_read", Value: 1},
			{Key: "created_at", Value: 1},
		})
		cur, err := Notifications.DB.Collection(Notifications.Name).Find(
			reqCtx,
			bson.D{{Key: "id", Value: bson.D{{Key: "$in", Value: ids}}}},
			opts,
		)
		if err != nil {
			return nil, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Impossible de récupérer les données (Storage L2).",
				numan_error.Errorf("échec Find sur MongoDB (collection %s) : %w", Notifications.Name, err),
			)
		}
		defer func() {
			if closeErr := cur.Close(reqCtx); closeErr != nil {
				numan_log.Warn(reqCtx).Dep(numan_log.DepMongo).Collection(Notifications.Name).Operation("find_by_ids").Err(closeErr).Msg("mongo_cursor_close_failed")
			}
		}()

		notifs := make([]notification_models.NotificationPayload, 0, len(ids))
		for cur.Next(reqCtx) {
			var n notification_models.NotificationPayload
			if err := decodeNotificationPayloadFast(cur.Current, &n); err != nil {
				return nil, numan_error.NewAppError(
					http.StatusInternalServerError,
					numan_error.CodeDatabaseError,
					"Impossible de traiter les notifications.",
					err,
				)
			}
			notifs = append(notifs, n)
		}
		if err := cur.Err(); err != nil {
			return nil, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Impossible de traiter les notifications.",
				err,
			)
		}
		return notifs, nil
	}

	filter := map[string]any{"id": map[string]any{"$in": ids}}

	docs, err := Notifications.GetContext(c, filter, nil)
	if err != nil {
		// Error already wrapped by Collection.Get; propagate it without wrapping again.
		return nil, err
	}

	notifs := make([]notification_models.NotificationPayload, 0, len(docs))
	for _, doc := range docs {
		var n notification_models.NotificationPayload
		if err := pkg.ToStruct(doc, &n); err != nil {
			return nil, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Impossible de traiter les notifications.",
				err,
			)
		}
		notifs = append(notifs, n)
	}
	return notifs, nil
}
