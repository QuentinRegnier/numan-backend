package mongo

import (
	"context"
	"net/http"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/notification_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"go.mongodb.org/mongo-driver/bson"
	mongodrv "go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

// MongoGetLatestNotificationCursor récupère en projection minimale (id, created_at) la notification
// la plus récente de l'utilisateur en L2 MongoDB (retourne found=false si aucune notification).
func MongoGetLatestNotificationCursor(ctx context.Context, userID int64) (int64, int64, bool, error) {
	if Notifications == nil || Notifications.DB == nil {
		return 0, 0, false, nil
	}
	reqCtx, cancel := contextWithDefaultTimeout(ctx)
	defer cancel()

	var doc struct {
		ID        int64 `bson:"id"`
		CreatedAt int64 `bson:"created_at"`
	}
	opts := options.FindOne().
		SetSort(bson.D{{Key: "created_at", Value: -1}}).
		SetProjection(bson.D{{Key: "id", Value: 1}, {Key: "created_at", Value: 1}})
	err := Notifications.DB.Collection(Notifications.Name).FindOne(reqCtx, bson.M{"user_id": userID}, opts).Decode(&doc)
	if err != nil {
		if numan_error.Is(err, mongodrv.ErrNoDocuments) {
			return 0, 0, false, nil
		}
		return 0, 0, false, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Impossible de lire le curseur de notification (Storage L2).",
			err,
		)
	}
	return doc.ID, doc.CreatedAt, doc.ID > 0, nil
}

// MongoLoadNotificationsPaginated récupère l'historique d'un utilisateur par lots (L2 Fallback absolu).
// Le tri se fait par ordre chronologique décroissant (les plus récentes en premier).
func MongoLoadNotificationsPaginated(c context.Context, userID int64, limit int64, offset int64) ([]notification_models.NotificationPayload, error) {
	if Notifications == nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeDatabaseError,
			"Le service de base de données est momentanément indisponible.",
			numan_error.New("MongoDB collection 'Notifications' is not initialized"),
		)
	}

	// Fast-path : décodage BSON direct sans réflexion ni allocation de map[string]any.
	if Notifications.DB != nil {
		reqCtx, cancel := contextWithDefaultTimeout(c)
		defer cancel()

		opts := options.Find().
			SetSort(bson.D{{Key: "created_at", Value: -1}}).
			SetSkip(offset).
			SetLimit(limit).
			SetProjection(bson.D{
				{Key: "_id", Value: 0},
				{Key: "id", Value: 1},
				{Key: "user_id", Value: 1},
				{Key: "actor_id", Value: 1},
				{Key: "type", Value: 1},
				{Key: "target_id", Value: 1},
				{Key: "is_read", Value: 1},
				{Key: "created_at", Value: 1},
			})
		cur, err := Notifications.DB.Collection(Notifications.Name).Find(reqCtx, bson.D{{Key: "user_id", Value: userID}}, opts)
		if err != nil {
			return nil, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeDatabaseError,
				"Impossible de lire les données paginées (Storage L2).",
				numan_error.Errorf("échec Find paginé sur MongoDB (collection %s) : %w", Notifications.Name, err),
			)
		}
		defer func() {
			if closeErr := cur.Close(reqCtx); closeErr != nil {
				numan_log.Warn(reqCtx).Dep(numan_log.DepMongo).Collection(Notifications.Name).Operation("find_paginated").Err(closeErr).Msg("mongo_cursor_close_failed")
			}
		}()

		notifs := make([]notification_models.NotificationPayload, 0, min(limit, 128))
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

	filter := map[string]any{"user_id": userID}
	sort := map[string]any{"created_at": -1}

	docs, err := Notifications.GetPaginatedContext(c, filter, sort, offset, limit)
	if err != nil {
		// Error already wrapped by Collection.GetPaginated; propagate it without wrapping again.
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
