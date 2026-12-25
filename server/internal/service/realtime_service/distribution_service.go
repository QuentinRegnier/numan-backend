package realtime_service

import (
	"context"
	"net/http"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	json "github.com/goccy/go-json"
)

// ############################################################################
// # DTO ET MÉTHODES DE DISTRIBUTION TEMPS RÉEL (REDIS PUB/SUB)
// ############################################################################

// wsEvent représente la structure générique JSON envoyée aux instances clientes WebSockets.
type wsEvent struct {
	EventType string `json:"event_type"`
	Payload   any    `json:"payload"`
}

// DistributeToUsers distribue un événement ciblé à un lot spécifique d'utilisateurs (Fan-Out).
func DistributeToUsers(ctx context.Context, eventType string, payload any, targetUserIDs []int64) error {
	if len(targetUserIDs) == 0 {
		return nil
	}

	websocketEvent := wsEvent{
		EventType: eventType,
		Payload:   payload,
	}

	serializedEvent, errMarshal := json.Marshal(websocketEvent)
	if errMarshal != nil {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Erreur lors de la sérialisation de l'événement WebSocket", errMarshal)
	}

	// Appel pur du Repository Redis (Pub/Sub)
	errRedis := redis.ChannelUser.PublishMultiple(ctx, targetUserIDs, serializedEvent)
	if errRedis != nil {
		return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeCacheError, "Échec de la publication multiple sur le ChannelUser Redis", errRedis)
	}

	return nil
}

// DistributeToUser distribue un événement ciblé à un seul utilisateur sans allocation de slice.
func DistributeToUser(ctx context.Context, eventType string, payload any, targetUserID int64) error {
	if targetUserID <= 0 {
		return nil
	}

	websocketEvent := wsEvent{
		EventType: eventType,
		Payload:   payload,
	}

	serializedEvent, errMarshal := json.Marshal(websocketEvent)
	if errMarshal != nil {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Erreur lors de la sérialisation de l'événement WebSocket", errMarshal)
	}

	errRedis := redis.ChannelUser.PublishInt64(ctx, targetUserID, serializedEvent)
	if errRedis != nil {
		return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeCacheError, "Échec de la publication sur le ChannelUser Redis", errRedis)
	}

	return nil
}

// DistributeRawToUser publie un événement WebSocket déjà sérialisé en JSON à un seul utilisateur
// sans allocation de slice ni réflexion json.Marshal.
func DistributeRawToUser(ctx context.Context, targetUserID int64, serializedEvent []byte) error {
	if targetUserID <= 0 {
		return nil
	}
	errRedis := redis.ChannelUser.PublishInt64(ctx, targetUserID, serializedEvent)
	if errRedis != nil {
		return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeCacheError, "Échec de la publication sur le ChannelUser Redis", errRedis)
	}
	return nil
}

// DistributeToCommunity distribue un événement global à une Room entière (Mode Twitch / Communauté).
func DistributeToCommunity(ctx context.Context, eventType string, payload any, communityID int64) error {
	websocketEvent := wsEvent{
		EventType: eventType,
		Payload:   payload,
	}

	serializedEvent, errMarshal := json.Marshal(websocketEvent)
	if errMarshal != nil {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Erreur lors de la sérialisation de l'événement WebSocket (Communauté)", errMarshal)
	}

	// Appel pur du Repository Redis (Pub/Sub)
	errRedis := redis.ChannelCommunity.Publish(ctx, communityID, serializedEvent)
	if errRedis != nil {
		return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeCacheError, "Échec de la publication sur le ChannelCommunity Redis", errRedis)
	}

	return nil
}
