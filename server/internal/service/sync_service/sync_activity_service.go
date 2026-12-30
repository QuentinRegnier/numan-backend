package sync_service

import (
	"context"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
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

	// ── ÉTAPE 0 : COURT-CIRCUIT O(1) SUR LE SOMMET DU ZSET L1 / L2 ──────────
	// Si le client fournit au moins un curseur non nul et que le sommet L1/L2 est déjà
	// couvert, on évite le MGET des 100 payloads et l'hydratation complète des acteurs/avatars.
	// Lorsque ClientUpdatedAt == 0 && ReadUpToID == 0, aucun ID Snowflake (> 0) ne peut être <= 0 :
	// on évite donc un RTT ZREVRANGE 0 0 inutile.
	if input.ClientUpdatedAt > 0 || input.ReadUpToID > 0 {
		if latestID, latestTs, found, errTop := cache_service.GetLatestNotificationCursorFromZSET(ctx, callerID); errTop == nil && found {
			if latestTs <= input.ClientUpdatedAt && latestID <= input.ReadUpToID {
				syncOutput.ServerUpdated = latestTs
				return syncOutput, nil
			}
		} else if latestID, latestTs, foundL2, errL2 := mongo.MongoGetLatestNotificationCursor(ctx, callerID); errL2 == nil {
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

	// ── ÉTAPE 1 : FETCH & FILTRAGE PRÉ-HYDRATATION (L1 -> L2) ───────────────
	// L'offset 0 et limit 100 garantissent l'aspiration du sommet du ZSET chronologique.
	// GetNotificationsSince coupe les payloads bruts selon (ClientUpdatedAt, ReadUpToID)
	// AVANT d'hydrater les acteurs et avatars signés.
	newNotifications, latestServerTimestamp, errFetch := notification_service.GetNotificationsSince(
		ctx,
		callerID,
		int64(variables.MaxZsetNotification),
		input.ClientUpdatedAt,
		input.ReadUpToID,
	)
	if errFetch != nil {
		// Error already wrapped by notification_service.GetNotificationsSince; propagate it without wrapping again.
		return syncOutput, errFetch
	}

	if latestServerTimestamp == 0 {
		syncOutput.ServerUpdated = domain.NowMillis()
		return syncOutput, nil
	}

	syncOutput.ServerUpdated = latestServerTimestamp
	if len(newNotifications) == 0 {
		return syncOutput, nil
	}

	syncOutput.NeedUpdate = true
	syncOutput.Notifications = newNotifications

	return syncOutput, nil
}
