package object_cache_service

import (
	"bytes"
	"context"
	"net/http"
	"sync"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/notification_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/mongo"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/vmihailenco/msgpack/v5"
)

const maxPooledNotifBatchCap = 128 * 1024

var notifBatchBufPool = sync.Pool{
	New: func() any {
		return bytes.NewBuffer(make([]byte, 0, 4096))
	},
}

// ############################################################################
// # SERVICE : OBJECT CACHE (NOTIFICATIONS LFU & PIPELINE D'HYDRATATION)
// ############################################################################

// SetNotificationInObjectCache sauvegarde une notification dans le cache LFU.
func SetNotificationInObjectCache(ctx context.Context, notificationPayload notification_models.NotificationPayload) error {
	errRedis := redis.NotificationsObj.SetObjectInt64(ctx, notificationPayload.ID, notificationPayload)
	if errRedis != nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible de sauvegarder la notification dans l'Object Cache.",
			errRedis,
		)
	}
	return nil
}

// SetNotificationsInObjectCacheBatch sauvegarde un lot de notifications dans l'Object Cache L1 en 1 RTT (Pipeline)
// en encodant tous les payloads dans un unique buffer poolé sans allocation par élément.
func SetNotificationsInObjectCacheBatch(ctx context.Context, payloads []notification_models.NotificationPayload) error {
	if len(payloads) == 0 {
		return nil
	}
	type sliceSpan struct {
		id    int64
		start int
		end   int
	}
	buf := notifBatchBufPool.Get().(*bytes.Buffer)
	buf.Reset()
	defer func() {
		if buf.Cap() <= maxPooledNotifBatchCap {
			notifBatchBufPool.Put(buf)
		}
	}()

	enc := msgpack.GetEncoder()
	enc.Reset(buf)
	spans := make([]sliceSpan, 0, len(payloads))
	for _, p := range payloads {
		start := buf.Len()
		if err := enc.Encode(p); err != nil {
			buf.Truncate(start)
			numan_log.Warn(ctx).Err(err).Dep(numan_log.DepRedis).Entity("notification", p.ID).Msg("notification_batch_marshal_failed")
			continue
		}
		spans = append(spans, sliceSpan{id: p.ID, start: start, end: buf.Len()})
	}
	msgpack.PutEncoder(enc)

	if len(spans) == 0 {
		return nil
	}
	rawSlab := buf.Bytes()
	items := make([]redis.EncodedInt64Item, len(spans))
	for i, sp := range spans {
		items[i] = redis.EncodedInt64Item{ID: sp.id, Data: rawSlab[sp.start:sp.end]}
	}
	if errRedis := redis.NotificationsObj.SetManyRaw(ctx, items); errRedis != nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible de sauvegarder le lot de notifications dans l'Object Cache.",
			errRedis,
		)
	}
	return nil
}

// GetNotificationsView est le Pipeline d'Hydratation L1 -> L2 pour les notifications.
// Renvoie strictement les Payloads bruts (La couche haute s'occupera de forger la View).
func GetNotificationsView(ctx context.Context, targetNotificationIDs []int64) ([]notification_models.NotificationPayload, error) {
	if len(targetNotificationIDs) == 0 {
		return []notification_models.NotificationPayload{}, nil
	}

	// ── ÉTAPE 1 : TENTATIVE L1 (MGET SANS MAP INTERMÉDIAIRE) ────────────────
	raws, found, errMGet := redis.NotificationsObj.MGetInt64Strings(ctx, targetNotificationIDs)
	orderedPayloads := make([]notification_models.NotificationPayload, len(targetNotificationIDs))
	validFlags := make([]bool, len(targetNotificationIDs))
	var missingIDs []int64

	if errMGet != nil {
		numan_log.Warn(ctx).Err(errMGet).Dep(numan_log.DepRedis).Msg("notifications_l1_mget_failed")
		missingIDs = targetNotificationIDs
	} else {
		for i, targetID := range targetNotificationIDs {
			if !found[i] {
				missingIDs = append(missingIDs, targetID)
				continue
			}
			if errDecode := redis.UnmarshalMsgPackString(raws[i], &orderedPayloads[i]); errDecode == nil {
				validFlags[i] = true
			} else {
				numan_log.Warn(ctx).Err(errDecode).Dep(numan_log.DepRedis).Entity("notification", targetID).Msg("notification_l1_unmarshal_failed")
				missingIDs = append(missingIDs, targetID)
			}
		}
	}

	// Fast-path 100% cache hit : aucune allocation de map, aucun fallback L2.
	if len(missingIDs) == 0 {
		return orderedPayloads, nil
	}

	// ── ÉTAPE 2 : FALLBACK L2 (MONGO WARM STORAGE) ──────────────────────────
	mongoNotificationsList, errMongo := mongo.MongoLoadNotificationsByIDs(ctx, missingIDs)
	if errMongo == nil && len(mongoNotificationsList) > 0 {
		mongoByID := make(map[int64]notification_models.NotificationPayload, len(mongoNotificationsList))
		for _, mongoNotification := range mongoNotificationsList {
			mongoByID[mongoNotification.ID] = mongoNotification
		}
		for i, targetID := range targetNotificationIDs {
			if !validFlags[i] {
				if mp, ok := mongoByID[targetID]; ok {
					orderedPayloads[i] = mp
					validFlags[i] = true
				}
			}
		}

		// PROMOTION L2 -> L1 (Auto-guérison asynchrone batchée en 1 goroutine / 1 RTT)
		go func(batch []notification_models.NotificationPayload) {
			backgroundCtx := numan_log.DetachContext(ctx)
			if err := SetNotificationsInObjectCacheBatch(backgroundCtx, batch); err != nil {
				numan_log.Warn(backgroundCtx).Err(err).Dep(numan_log.DepRedis).Count(len(batch)).Action(numan_log.ActionHydrate).Msg("notification_l1_rehydration_from_l2_failed")
			}
		}(mongoNotificationsList)
	} else if errMongo != nil {
		numan_log.Warn(ctx).Err(errMongo).Dep(numan_log.DepMongo).Count(len(missingIDs)).Msg("notifications_l2_fallback_failed")
	}

	// ── ÉTAPE 3 : ASSEMBLAGE FINAL (CONSERVE L'ORDRE ET EXCLUT LES ABSENTS) ──
	finalHydratedNotificationsList := make([]notification_models.NotificationPayload, 0, len(targetNotificationIDs))
	for i := range targetNotificationIDs {
		if validFlags[i] {
			finalHydratedNotificationsList = append(finalHydratedNotificationsList, orderedPayloads[i])
		}
	}

	return finalHydratedNotificationsList, nil
}
