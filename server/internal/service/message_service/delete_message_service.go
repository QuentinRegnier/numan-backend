package message_service

import (
	"context"
	"strconv"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/compliance_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/message_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/compliance_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/realtime_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/security_service"
)

// ############################################################################
// # SERVICE : RÉTRACTATION D'UN MESSAGE (SOFT DELETE)
// ############################################################################

// DeleteMessage gère la suppression logique d'un message, retire son indexation L1,
// et propage l'événement de destruction aux clients connectés.
func DeleteMessage(ctx context.Context, callerID int64, input message_models.DeleteMessageInput) (message_models.DeleteMessageOutput, error) {
	if callerID <= 0 {
		return message_models.DeleteMessageOutput{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'identifiant utilisateur est invalide.", nil)
	}
	if err := input.Validate(); err != nil {
		// Error already wrapped by input.Validate; propagate it without wrapping again.
		return message_models.DeleteMessageOutput{}, err
	}

	// ── ÉTAPE 1 : CONTRÔLE D'ACCÈS ZERO-TRUST (CASCADE L1->L2->L3) ──────────

	messagePayload, errSecurity := security_service.LeftMessage(ctx, input.MessageID, callerID)
	if errSecurity != nil {
		// Error already wrapped by security_service.LeftMessage; propagate it without wrapping again.
		return message_models.DeleteMessageOutput{}, errSecurity // Renvoie CodeNotFound ou CodeForbidden
	}

	// ── ÉTAPE 2 : APPLICATION DE LA SUPPRESSION (SOFT DELETE) ───────────────

	messagePayload.Visibility = false
	messagePayload.UpdatedAt = domain.NowMillis()

	// ── ÉTAPE 3 : PURGE INSTANTANÉE DU CACHE L1 (RAM) ───────────────────────

	// A. Destruction totale de l'objet JSON (Libération de la RAM pour les autres objets LFU)
	if errDelObj := object_cache_service.DeleteMessageFromObjectCache(ctx, messagePayload.ID); errDelObj != nil {
		numan_log.Warn(ctx).Err(errDelObj).Dep(numan_log.DepRedis).MessageID(messagePayload.ID).ConversationID(messagePayload.ConversationID).Action(numan_log.ActionEvict).Msg("message_object_cache_evict_failed")
	}

	// B. Retrait de l'ID du ZSET de l'historique de la conversation pour éviter de créer un "trou" (nil) au prochain GET.
	if errZRem := redis.MessagesIndex.ZRem(ctx, messagePayload.ConversationID, strconv.FormatInt(messagePayload.ID, 10)); errZRem != nil {
		numan_log.Warn(ctx).Err(errZRem).Dep(numan_log.DepRedis).MessageID(messagePayload.ID).ConversationID(messagePayload.ConversationID).Action(numan_log.ActionEvict).Msg("message_index_remove_failed")
	}

	// ── ÉTAPE 4 : PERSISTANCE ASYNCHRONE (WRITE-BEHIND) ─────────────────────

	// On demande une ActionDelete afin d'exécuter messaging.func_bulk_soft_delete_messages et la purge immédiate des réactions.
	errQueue := redis.EnqueueDB(ctx, messagePayload.ID, messagePayload.ConversationID, redis.EntityMessage, redis.ActionDelete, messagePayload, redis.TargetAll)
	if errQueue != nil {
		// Error already wrapped by redis.EnqueueDB; propagate it without wrapping again.
		return message_models.DeleteMessageOutput{}, errQueue
	}
	compliance_service.RecordLCENEvent(ctx, callerID, 0, compliance_models.LCENActionDelete, compliance_models.LCENEntityMessage, messagePayload.ID)

	// ── ÉTAPE 5 : SYNCHRONISATION TEMPS RÉEL (ASYNCHRONE) ───────────────────

	go func() {
		backgroundCtx := numan_log.DetachContext(ctx)

		errBroadcast := realtime_service.BroadcastToConversation(backgroundCtx, messagePayload.ConversationID, "message.deleted", messagePayload)
		if errBroadcast != nil {
			numan_log.Warn(backgroundCtx).Err(errBroadcast).Dep(numan_log.DepWebSocket).ConversationID(messagePayload.ConversationID).MessageID(messagePayload.ID).Msg("message_deleted_ws_broadcast_failed")
		}

		// SYNC LEDGER (Trigger granulaire pour muter le SQLite des clients hors ligne)
		participantsStringList, errMembers := redis.ConvParticipants.SMembers(backgroundCtx, messagePayload.ConversationID)
		if errMembers != nil {
			numan_log.Warn(backgroundCtx).Err(errMembers).Dep(numan_log.DepRedis).ConversationID(messagePayload.ConversationID).MessageID(messagePayload.ID).Msg("message_delete_participants_cache_read_failed")
			return
		}
		syncTargetIDs := pkg.ParseInt64List(participantsStringList)
		if errLedger := cache_service.RecordMessageMutation(backgroundCtx, messagePayload.ConversationID, messagePayload.ID, syncTargetIDs); errLedger != nil {
			numan_log.Warn(backgroundCtx).Err(errLedger).Dep(numan_log.DepRedis).ConversationID(messagePayload.ConversationID).MessageID(messagePayload.ID).Action(numan_log.ActionSync).Msg("message_delete_sync_ledger_record_failed")
		}
	}()

	// ── ÉTAPE 6 : MARQUAGE D'ACTIVITÉ (DIRTY FLAG) ──────────────────────────

	latestActivityTimestampMs := cache_service.TouchInboxActivity(ctx, callerID)

	return message_models.DeleteMessageOutput{
		InboxUpdateAt: latestActivityTimestampMs,
	}, nil
}
