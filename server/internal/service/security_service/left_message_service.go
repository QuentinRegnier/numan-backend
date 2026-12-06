package security_service

import (
	"context"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/message_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/mongo"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
)

// ############################################################################
// # SERVICE DE SÉCURITÉ : DROITS DE PROPRIÉTÉ D'UN MESSAGE
// ############################################################################

// LeftMessage récupère un message complet (L1 -> L2 -> L3) et vérifie
// que l'utilisateur appelant est bien l'auteur du message ciblé.
func LeftMessage(ctx context.Context, messageID int64, userID int64) (message_models.MessagePayload, error) {
	var messagePayload message_models.MessagePayload
	var isMessageFound bool

	// ── ÉTAPE 1 : TENTATIVE L1 (OBJECT CACHE - LFU) ─────────────────────────

	if cachedMessage, err := object_cache_service.GetMessageFromObjectCache(ctx, messageID); err == nil && cachedMessage.ID != 0 {
		messagePayload = cachedMessage
		isMessageFound = true
	} else {

		// ── ÉTAPE 2 : TENTATIVE L2 (MONGODB WARM STORAGE) ───────────────────

		mongoMessagesList, errMongo := mongo.MongoLoadMessagesByIDs(ctx, []int64{messageID})
		if errMongo == nil && len(mongoMessagesList) > 0 {
			messagePayload = mongoMessagesList[0]
			isMessageFound = true

			// AUTO-GUÉRISON L1 (Immédiat en RAM)
			if errSet := object_cache_service.SetMessageInObjectCache(ctx, messagePayload); errSet != nil {
				numan_log.Warn(ctx).Err(errSet).Dep(numan_log.DepRedis).MessageID(messagePayload.ID).Action(numan_log.ActionHydrate).Msg("left_message_l1_heal_from_l2_failed")
			}

		} else {

			// ── ÉTAPE 3 : FALLBACK ABSOLU L3 (POSTGRESQL COLD STORAGE) ──────

			pgMessagesList, errPg := postgres.FuncLoadMessagesByIDs(ctx, []int64{messageID})
			if errPg != nil {
				// Error already wrapped by FuncLoadMessagesByIDs; propagate it without wrapping again.
				return message_models.MessagePayload{}, errPg
			}

			if len(pgMessagesList) > 0 {
				messagePayload = pgMessagesList[0]
				isMessageFound = true

				// AUTO-GUÉRISON L1 (Immédiat en RAM)
				if errSet := object_cache_service.SetMessageInObjectCache(ctx, messagePayload); errSet != nil {
					numan_log.Warn(ctx).Err(errSet).Dep(numan_log.DepRedis).MessageID(messagePayload.ID).Action(numan_log.ActionHydrate).Msg("left_message_l1_heal_from_l3_failed")
				}

				// AUTO-GUÉRISON L2 (Asynchrone via Worker Mongo)
				go func(msg message_models.MessagePayload) {
					backgroundCtx := numan_log.DetachContext(ctx)
					// PartitionKey = ConversationID pour grouper les messages chronologiquement
					if errQueue := redis.EnqueueDB(backgroundCtx, msg.ID, msg.ConversationID, redis.EntityMessage, redis.ActionUpdate, msg, redis.TargetMongo); errQueue != nil {
						numan_log.Warn(backgroundCtx).Err(errQueue).Dep(numan_log.DepRedis).MessageID(msg.ID).Action(numan_log.ActionHydrate).Msg("left_message_l2_heal_enqueue_failed")
					}
				}(messagePayload)
			}
		}
	}

	// ── ÉTAPE 4 : VÉRIFICATION DES RÈGLES DE SÉCURITÉ ───────────────────────

	if !isMessageFound || !messagePayload.Visibility {
		// Furtivité absolue : on ne dit pas si le message existe mais est caché (Soft Delete)
		return message_models.MessagePayload{}, numan_error.NewNotFound(numan_error.CodeNotFound, "Message introuvable.", nil)
	}

	if messagePayload.SenderID != userID {
		return message_models.MessagePayload{}, numan_error.NewForbidden(numan_error.CodeForbidden, "Accès refusé : vous n'êtes pas l'auteur de ce message.", nil)
	}

	return messagePayload, nil
}
