package sync_service

import (
	"context"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/notification_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/sync_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/mongo"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/notification_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// ############################################################################
// # SERVICE : DELTA SYNC DU CENTRE D'ACTIVITÉS
// ############################################################################

// SyncActivity vérifie le delta temporel et les curseurs ID pour ne renvoyer
// que les nouvelles notifications sans hydratations inutiles.
func SyncActivity(ctx context.Context, callerID int64, input sync_models.SyncActivityInput) (sync_models.SyncActivityOutput, error) {
	if callerID <= 0 {
		return sync_models.SyncActivityOutput{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'identifiant utilisateur est invalide.", nil)
	}
	if err := input.Validate(); err != nil {
		// Error already wrapped by sync_models.SyncActivityInput.Validate; propagate it without wrapping again.
		return sync_models.SyncActivityOutput{}, err
	}

	syncOutput := sync_models.SyncActivityOutput{
		NeedUpdate: false,
	}

	// ── ÉTAPE 0 : COURT-CIRCUIT O(1) SUR LE SOMMET DU ZSET L1 ───────────────
	// Si le sommet L1 existe et est déjà couvert par les curseurs du client,
	// on évite le MGET des 100 payloads et l'hydratation complète des acteurs/avatars.
	if latestID, latestTs, found, errTop := cache_service.GetLatestNotificationCursorFromZSET(ctx, callerID); errTop == nil && found {
		if latestTs <= input.ClientUpdatedAt && latestID <= input.ReadUpToID {
			syncOutput.ServerUpdated = latestTs
			return syncOutput, nil
		}
	} else if input.ClientUpdatedAt > 0 || input.ReadUpToID > 0 {
		// Miss L1 : court-circuit L2 en projection minimale {id, created_at} avant de charger/hydrater 100 payloads.
		if latestID, latestTs, foundL2, errL2 := mongo.MongoGetLatestNotificationCursor(ctx, callerID); errL2 == nil {
			if !foundL2 {
				syncOutput.ServerUpdated = domain.NowMillis()
				return syncOutput, nil
			}
			if latestTs <= input.ClientUpdatedAt && latestID <= input.ReadUpToID {
				syncOutput.ServerUpdated = latestTs
				return syncOutput, nil
			}
		}
	}

	// ── ÉTAPE 1 : FETCH DES DERNIERS ÉVÉNEMENTS (L1 -> L2) ──────────────────

	// L'offset 0 et limit 100 garantissent l'aspiration du sommet du ZSET chronologique.
	requestPayload := notification_models.GetNotificationsInput{
		Limit:  int64(variables.MaxZsetNotification),
		Offset: 0,
		Force:  false,
	}

	recentNotificationViews, errFetch := notification_service.GetNotifications(ctx, callerID, requestPayload)
	if errFetch != nil {
		// Error already wrapped by notification_service.GetNotifications; propagate it without wrapping again.
		return syncOutput, errFetch
	}

	if len(recentNotificationViews) == 0 {
		syncOutput.ServerUpdated = domain.NowMillis()
		return syncOutput, nil
	}

	// ── ÉTAPE 2 : ÉVALUATION DU DELTA TEMPOREL (RÉSOLUTION CONFLIT) ─────────

	latestNotificationView := recentNotificationViews[0]
	latestServerTimestamp := latestNotificationView.CreatedAt
	syncOutput.ServerUpdated = latestServerTimestamp

	// Si l'événement le plus récent côté serveur est <= au cache client,
	// ET que le dernier Snowflake ID lu est couvert, le client est parfaitement à jour.
	if latestServerTimestamp <= input.ClientUpdatedAt && latestNotificationView.ID <= input.ReadUpToID {
		return syncOutput, nil
	}

	// ── ÉTAPE 3 : FILTRAGE CHIRURGICAL ZERO-COPY (O(N)) ─────────────────────
	// Le ZSET est trié de manière strictement décroissante chronologiquement.
	// On détermine l'index de coupure et on retourne un sub-slice sans copier
	// les structs NotificationView ni réallouer de tableau.
	cutIdx := 0
	for _, notificationView := range recentNotificationViews {
		if notificationView.ID > input.ReadUpToID || notificationView.CreatedAt > input.ClientUpdatedAt {
			cutIdx++
		} else {
			break
		}
	}

	if cutIdx == 0 {
		return syncOutput, nil
	}

	syncOutput.NeedUpdate = true
	syncOutput.Notifications = recentNotificationViews[:cutIdx]

	return syncOutput, nil
}
