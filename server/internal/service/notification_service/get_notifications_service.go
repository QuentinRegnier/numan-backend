package notification_service

import (
	"context"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/notification_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/mongo"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
)

// ############################################################################
// # SERVICE : RÉCUPÉRATION PAGINÉE DES NOTIFICATIONS (CASCADE)
// ############################################################################

// fetchRawNotifications exécute la cascade L1 (ZSET + ObjectCache) -> L2 (MongoDB) avec
// auto-guérison asynchrone et renvoie les payloads bruts triés chronologiquement (desc).
func fetchRawNotifications(ctx context.Context, callerID int64, input notification_models.GetNotificationsInput) ([]notification_models.NotificationPayload, error) {
	// ── ÉTAPE 0 : MODE FORCE (PURGE RAM) ────────────────────────────────────

	if input.Force {
		if errPurge := cache_service.PurgeNotificationsZSET(ctx, callerID); errPurge != nil {
			numan_log.Warn(ctx).Err(errPurge).Dep(numan_log.DepRedis).Action(numan_log.ActionEvict).Msg("notifications_zset_purge_failed")
		}
	}

	var orderedNotificationIDs []int64
	var errCacheIndex error

	// ── ÉTAPE 1 : TENTATIVE L1 (INDEX ZSET REDIS) ───────────────────────────

	if input.Offset < 100 && !input.Force {
		orderedNotificationIDs, errCacheIndex = cache_service.GetNotificationIDsFromZSET(ctx, callerID, input.Offset, input.Limit)
	}

	// ── ÉTAPE 2 : DÉPASSEMENT OU CACHE MISS -> FALLBACK L2 (MONGODB) ────────

	if errCacheIndex != nil || len(orderedNotificationIDs) == 0 {
		notificationsFromMongo, errMongo := mongo.MongoLoadNotificationsPaginated(ctx, callerID, input.Limit, input.Offset)
		if errMongo != nil {
			// Error already wrapped by mongo.MongoLoadNotificationsPaginated; propagate it without wrapping again.
			return nil, errMongo
		}

		// AUTO-GUÉRISON L2 -> L1 (Mise en cache Object Cache et ZSET batchée)
		if len(notificationsFromMongo) > 0 {
			go func(notifsBatch []notification_models.NotificationPayload, targetUserID int64, currentOffset int64) {
				backgroundCtx := numan_log.DetachContext(ctx)
				if errSet := object_cache_service.SetNotificationsInObjectCacheBatch(backgroundCtx, notifsBatch); errSet != nil {
					numan_log.Warn(backgroundCtx).Err(errSet).Dep(numan_log.DepRedis).Count(len(notifsBatch)).Action(numan_log.ActionHydrate).Msg("notification_object_cache_rehydrate_failed")
				}
				if currentOffset < 100 {
					if errZSet := cache_service.AddUserNotificationsToZSETBatch(backgroundCtx, targetUserID, notifsBatch); errZSet != nil {
						numan_log.Warn(backgroundCtx).Err(errZSet).Dep(numan_log.DepRedis).Count(len(notifsBatch)).Action(numan_log.ActionHydrate).Msg("notification_zset_rehydrate_failed")
					}
				}
			}(notificationsFromMongo, callerID, input.Offset)
		}

		return notificationsFromMongo, nil
	}

	// ── ÉTAPE 3 : CACHE HIT -> LECTURE MASSIVE DEPUIS L1 (MGET) ─────────────

	notificationsPayloadsFromCache, errObjectCache := object_cache_service.GetNotificationsView(ctx, orderedNotificationIDs)
	if errObjectCache != nil {
		return nil, numan_error.NewInternal(errObjectCache)
	}
	return notificationsPayloadsFromCache, nil
}

// GetNotifications orchestre la cascade de lecture L1 -> L2 avec auto-guérison de
// la Boîte aux lettres de l'utilisateur. Note: Les notifications n'ont pas de stockage froid L3.
func GetNotifications(ctx context.Context, callerID int64, input notification_models.GetNotificationsInput) ([]notification_models.NotificationView, error) {
	if callerID <= 0 {
		return nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'identifiant utilisateur est invalide.", nil)
	}
	if err := input.Validate(); err != nil {
		// Error already wrapped by input.Validate; propagate it without wrapping again.
		return nil, err
	}
	if input.Limit == 0 {
		input.Limit = 20
	}

	rawPayloads, err := fetchRawNotifications(ctx, callerID, input)
	if err != nil {
		return nil, err
	}

	// ── ÉTAPE 4 : ASSEMBLAGE FINAL DES DTO (BATCH IDENTITÉS + AVATARS) ──────

	return hydrateNotificationViewsBatch(ctx, callerID, rawPayloads), nil
}

// GetNotificationsSince récupère les notifications plus récentes que les curseurs
// (clientUpdatedAt, readUpToID) en filtrant les payloads bruts AVANT l'hydratation
// des identités acteurs et des avatars signés.
// Retourne (views, latestCreatedAt, err) où latestCreatedAt vaut 0 si la boîte est vide.
func GetNotificationsSince(ctx context.Context, callerID int64, limit int64, clientUpdatedAt int64, readUpToID int64) ([]notification_models.NotificationView, int64, error) {
	if callerID <= 0 {
		return nil, 0, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'identifiant utilisateur est invalide.", nil)
	}
	input := notification_models.GetNotificationsInput{
		Limit:  limit,
		Offset: 0,
		Force:  false,
	}
	if err := input.Validate(); err != nil {
		return nil, 0, err
	}
	if input.Limit == 0 {
		input.Limit = 20
	}

	rawPayloads, err := fetchRawNotifications(ctx, callerID, input)
	if err != nil {
		return nil, 0, err
	}
	if len(rawPayloads) == 0 {
		return make([]notification_models.NotificationView, 0), 0, nil
	}

	latestCreatedAt := rawPayloads[0].CreatedAt
	if latestCreatedAt <= clientUpdatedAt && rawPayloads[0].ID <= readUpToID {
		return make([]notification_models.NotificationView, 0), latestCreatedAt, nil
	}

	cutIdx := 0
	for _, p := range rawPayloads {
		if p.ID > readUpToID || p.CreatedAt > clientUpdatedAt {
			cutIdx++
		} else {
			break
		}
	}
	if cutIdx == 0 {
		return make([]notification_models.NotificationView, 0), latestCreatedAt, nil
	}

	return hydrateNotificationViewsBatch(ctx, callerID, rawPayloads[:cutIdx]), latestCreatedAt, nil
}
