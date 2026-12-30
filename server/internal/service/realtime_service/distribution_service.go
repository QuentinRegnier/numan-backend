package realtime_service

import (
	"context"
	"net/http"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/realtime_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	json "github.com/goccy/go-json"
)

// ############################################################################
// # DISTRIBUTION TEMPS RÉEL SUR ENVELOPPE UNIVERSELLE WSEnvelope (NL-11)
// ############################################################################

// DistributeToUsers distribue un événement ciblé à un lot d'utilisateurs dans l'enveloppe universelle WSEnvelope.
func DistributeToUsers(ctx context.Context, eventType string, payload any, targetUserIDs []int64) error {
	if len(targetUserIDs) == 0 {
		return nil
	}

	env, errEnv := realtime_models.NewDataEnvelope(eventType, payload)
	if errEnv != nil {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Erreur lors de la sérialisation de l'événement WebSocket", errEnv)
	}
	return DistributeEnvelopeToUsers(ctx, env, targetUserIDs)
}

// DistributeToUser distribue un événement ciblé à un seul utilisateur dans l'enveloppe universelle WSEnvelope.
func DistributeToUser(ctx context.Context, eventType string, payload any, targetUserID int64) error {
	if targetUserID <= 0 {
		return nil
	}

	env, errEnv := realtime_models.NewDataEnvelope(eventType, payload)
	if errEnv != nil {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Erreur lors de la sérialisation de l'événement WebSocket", errEnv)
	}
	return DistributeEnvelopeToUser(ctx, env, targetUserID)
}

// DistributeNotifyToUsers diffuse une notification d'invalidation/changement de révision (mode `notify`, NL-11)
// afin que tous les appareils concernés déclenchent une synchronisation HTTP ciblée.
func DistributeNotifyToUsers(
	ctx context.Context,
	eventType, domainName string,
	resourceID, revision, prevRevision int64,
	hintPayload any,
	targetUserIDs []int64,
) error {
	if len(targetUserIDs) == 0 {
		return nil
	}
	env, errEnv := realtime_models.NewNotifyEnvelope(eventType, domainName, resourceID, revision, prevRevision, hintPayload)
	if errEnv != nil {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Erreur lors de la sérialisation de l'événement notify WebSocket", errEnv)
	}
	return DistributeEnvelopeToUsers(ctx, env, targetUserIDs)
}

// DistributeEnvelopeToUser publie une enveloppe universelle WSEnvelope déjà construite à un utilisateur.
func DistributeEnvelopeToUser(ctx context.Context, env realtime_models.WSEnvelope, targetUserID int64) error {
	if targetUserID <= 0 {
		return nil
	}
	serializedEvent, errMarshal := json.Marshal(env)
	if errMarshal != nil {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Erreur lors de la sérialisation de l'enveloppe WebSocket", errMarshal)
	}
	if errRedis := redis.ChannelUser.PublishInt64(ctx, targetUserID, serializedEvent); errRedis != nil {
		return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeCacheError, "Échec de la publication sur le ChannelUser Redis", errRedis)
	}
	return nil
}

// DistributeEnvelopeToUsers publie une enveloppe universelle WSEnvelope déjà construite à un lot d'utilisateurs.
func DistributeEnvelopeToUsers(ctx context.Context, env realtime_models.WSEnvelope, targetUserIDs []int64) error {
	if len(targetUserIDs) == 0 {
		return nil
	}
	serializedEvent, errMarshal := json.Marshal(env)
	if errMarshal != nil {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Erreur lors de la sérialisation de l'enveloppe WebSocket", errMarshal)
	}
	if errRedis := redis.ChannelUser.PublishMultiple(ctx, targetUserIDs, serializedEvent); errRedis != nil {
		return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeCacheError, "Échec de la publication multiple sur le ChannelUser Redis", errRedis)
	}
	return nil
}

// UserEventEntry associe un utilisateur cible à un événement WebSocket (type + payload).
type UserEventEntry struct {
	UserID    int64
	EventType string
	Payload   any
}

// DistributeBatchToUsers sérialise dans WSEnvelope et publie en un seul pipeline Redis un lot d'événements
// WebSocket distincts vers plusieurs utilisateurs (Cluster-safe via SPUBLISH).
func DistributeBatchToUsers(ctx context.Context, entries []UserEventEntry) error {
	if len(entries) == 0 {
		return nil
	}

	items := make([]redis.UserPublishItem, 0, len(entries))
	for _, entry := range entries {
		if entry.UserID <= 0 {
			continue
		}
		env, errEnv := realtime_models.NewDataEnvelope(entry.EventType, entry.Payload)
		if errEnv != nil {
			return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Erreur lors de la sérialisation de l'événement WebSocket", errEnv)
		}
		serializedEvent, errMarshal := json.Marshal(env)
		if errMarshal != nil {
			return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Erreur lors de la sérialisation de l'enveloppe WebSocket", errMarshal)
		}
		items = append(items, redis.UserPublishItem{
			UserID:  entry.UserID,
			Message: serializedEvent,
		})
	}
	if len(items) == 0 {
		return nil
	}

	if errRedis := redis.ExecPublishMultipleEventsToUsers(ctx, items); errRedis != nil {
		return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeCacheError, "Échec de la publication multiple sur le ChannelUser Redis", errRedis)
	}
	return nil
}

// DistributeToCommunity distribue un événement global à une Room entière dans l'enveloppe universelle WSEnvelope.
func DistributeToCommunity(ctx context.Context, eventType string, payload any, communityID int64) error {
	env, errEnv := realtime_models.NewDataEnvelope(eventType, payload)
	if errEnv != nil {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Erreur lors de la sérialisation de l'événement WebSocket (Communauté)", errEnv)
	}
	env.ResourceID = communityID

	serializedEvent, errMarshal := json.Marshal(env)
	if errMarshal != nil {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Erreur lors de la sérialisation de l'enveloppe WebSocket (Communauté)", errMarshal)
	}

	if errRedis := redis.ChannelCommunity.PublishInt64(ctx, communityID, serializedEvent); errRedis != nil {
		return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeCacheError, "Échec de la publication sur le ChannelCommunity Redis", errRedis)
	}

	return nil
}
