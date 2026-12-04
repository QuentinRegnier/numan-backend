package notification_service

import (
	"context"
	"net/http"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/notification_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/realtime_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// ############################################################################
// # SERVICE : ACQUITTEMENT (MARQUAGE COMME LU) DES NOTIFICATIONS
// ############################################################################

// MarkNotificationsAsRead met à jour le curseur de lecture de l'utilisateur (Watermark)
// en O(1) et synchronise l'état lu sur l'ensemble de ses appareils connectés.
func MarkNotificationsAsRead(ctx context.Context, userID int64, input notification_models.ReadNotificationsInput) (notification_models.ReadNotificationsOutput, error) {
	if userID <= 0 {
		return notification_models.ReadNotificationsOutput{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'identifiant utilisateur est invalide.", nil)
	}
	if err := input.Validate(); err != nil {
		// Error already wrapped by input.Validate; propagate it without wrapping again.
		return notification_models.ReadNotificationsOutput{}, err
	}

	// ── ÉTAPE 1 : ENREGISTREMENT INSTANTANÉ DU CURSEUR (RAM L1) ─────────────

	errRedis := redis.NotificationCursors.SetPrimitive(ctx, userID, input.ReadUpToID)
	if errRedis != nil {
		return notification_models.ReadNotificationsOutput{}, numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeCacheError, "Impossible de sauvegarder le curseur de lecture des notifications.", errRedis)
	}

	// ── ÉTAPE 2 : SYNCHRONISATION MULTI-APPAREILS (WEBSOCKETS) ──────────────

	websocketPayload := map[string]any{
		"read_up_to_id": input.ReadUpToID,
		"read_at":       domain.NowTime().Format(time.RFC3339),
	}

	errBroadcast := realtime_service.DistributeToUsers(ctx, variables.NotificationRead, websocketPayload, []int64{userID})
	if errBroadcast != nil {
		numan_log.Warn(ctx).Err(errBroadcast).Int64("user_id", userID).Str("event_type", variables.NotificationRead).Msg("Échec de la distribution WS pour " + variables.NotificationRead)
	}

	// ── ÉTAPE 3 : MARQUAGE D'ACTIVITÉ (DIRTY FLAG) ──────────────────────────

	latestActivityTimestampMs := cache_service.TouchActivityTimestamp(ctx, userID)

	return notification_models.ReadNotificationsOutput{
		ActivityUpdateAt: latestActivityTimestampMs,
	}, nil // Ne bloque pas le client HTTP pour une erreur WebSocket
}
