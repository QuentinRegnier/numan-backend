package notification_service

import (
	"context"
	"net/http"
	"strconv"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/notification_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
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

	now := domain.NowTime()
	latestActivityTimestampMs := now.UnixMilli()

	// ── ÉTAPE 1 & 3 : ENREGISTREMENT DU CURSEUR + DIRTY FLAG EN 1 RTT (PIPELINE CORE) ──

	errCursor, errActivity := redis.SetNotificationReadCursorAndActivity(ctx, userID, input.ReadUpToID, latestActivityTimestampMs)
	if errCursor != nil {
		return notification_models.ReadNotificationsOutput{}, numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeCacheError, "Impossible de sauvegarder le curseur de lecture des notifications.", errCursor)
	}
	if errActivity != nil {
		numan_log.Warn(ctx).Err(errActivity).Dep(numan_log.DepRedis).Msg("notification_activity_timestamp_update_failed")
	}

	// ── ÉTAPE 2 : SYNCHRONISATION MULTI-APPAREILS (WEBSOCKETS, ZÉRO RÉFLEXION) ──

	var wsBuf [256]byte
	serializedEvent := wsBuf[:0]
	serializedEvent = append(serializedEvent, `{"event_type":"`...)
	serializedEvent = append(serializedEvent, variables.NotificationRead...)
	serializedEvent = append(serializedEvent, `","payload":{"read_up_to_id":`...)
	serializedEvent = strconv.AppendInt(serializedEvent, input.ReadUpToID, 10)
	serializedEvent = append(serializedEvent, `,"read_at":"`...)
	serializedEvent = now.AppendFormat(serializedEvent, time.RFC3339)
	serializedEvent = append(serializedEvent, `"}}`...)

	if errBroadcast := realtime_service.DistributeRawToUser(ctx, userID, serializedEvent); errBroadcast != nil {
		numan_log.Warn(ctx).Err(errBroadcast).Dep(numan_log.DepWebSocket).Str("event_type", variables.NotificationRead).Msg("notification_read_ws_broadcast_failed")
	}

	return notification_models.ReadNotificationsOutput{
		ActivityUpdateAt: latestActivityTimestampMs,
	}, nil // Ne bloque pas le client HTTP pour une erreur WebSocket
}
