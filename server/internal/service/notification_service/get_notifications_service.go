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
		input.Limit = 50
	}

	// ── ÉTAPE 0 : MODE FORCE (PURGE RAM) ────────────────────────────────────

	if input.Force {
		if errPurge := cache_service.PurgeNotificationsZSET(ctx, callerID); errPurge != nil {
			numan_log.Warn(ctx).Err(errPurge).Int64("user_id", callerID).Action(numan_log.ActionEvict).Msg("Échec de la purge L1 des notifications")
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

		// AUTO-GUÉRISON L2 -> L1 (Mise en cache ZSET et Object JSON en parallèle)
		go func(notifsBatch []notification_models.NotificationPayload, currentOffset int64) {
			backgroundCtx := context.Background()
			for _, notificationPayload := range notifsBatch {
				if errSet := object_cache_service.SetNotificationInObjectCache(backgroundCtx, notificationPayload); errSet != nil {
					numan_log.Warn(backgroundCtx).Err(errSet).Entity("notification", notificationPayload.ID).Int64("user_id", notificationPayload.UserID).Action(numan_log.ActionHydrate).Msg("Échec de la réhydratation Object Cache d'une notification")
				}
				if currentOffset < 100 {
					if errZSet := cache_service.AddNotificationToZSET(backgroundCtx, notificationPayload.UserID, notificationPayload.ID, notificationPayload.CreatedAt); errZSet != nil {
						numan_log.Warn(backgroundCtx).Err(errZSet).Entity("notification", notificationPayload.ID).Int64("user_id", notificationPayload.UserID).Action(numan_log.ActionHydrate).Msg("Échec de la réhydratation ZSET d'une notification")
					}
				}
			}
		}(notificationsFromMongo, input.Offset)

		// Hydratation immédiate depuis les payloads BDD sans repasser par le cache L1
		var mongoGeneratedViews []notification_models.NotificationView
		for _, notificationPayload := range notificationsFromMongo {
			mongoGeneratedViews = append(mongoGeneratedViews, hydrateNotificationView(ctx, callerID, notificationPayload))
		}
		return mongoGeneratedViews, nil
	}

	// ── ÉTAPE 3 : CACHE HIT -> HYDRATATION MASSIVE DEPUIS L1 (MGET) ─────────

	notificationsPayloadsFromCache, errObjectCache := object_cache_service.GetNotificationsView(ctx, orderedNotificationIDs)
	if errObjectCache != nil {
		return nil, numan_error.NewInternal(errObjectCache)
	}

	// ── ÉTAPE 4 : ASSEMBLAGE FINAL DES DTO (BOUCLE O(N)) ────────────────────

	finalHydratedViews := make([]notification_models.NotificationView, 0, len(notificationsPayloadsFromCache))
	for _, notificationPayload := range notificationsPayloadsFromCache {
		finalHydratedViews = append(finalHydratedViews, hydrateNotificationView(ctx, callerID, notificationPayload))
	}

	return finalHydratedViews, nil
}
