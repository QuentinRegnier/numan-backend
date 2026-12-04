package message_service

import (
	"context"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/message_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/realtime_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/security_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/QuentinRegnier/numan-backend/server/internal/worker"
)

// ############################################################################
// # SERVICE : RETRAIT D'UNE RÉACTION (UNREACT)
// ############################################################################

// UnreactToMessage gère le retrait ciblé d'une réaction sur un message via le Hash Cache.
func UnreactToMessage(ctx context.Context, callerID int64, input message_models.UnreactMessageInput) error {
	if callerID <= 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'identifiant utilisateur est invalide.", nil)
	}
	if err := input.Validate(); err != nil {
		// Error already wrapped by input.Validate; propagate it without wrapping again.
		return err
	}

	// ── ÉTAPE 1 : CONTRÔLE D'ACCÈS AU MESSAGE (ZERO-TRUST) ──────────────────

	messagePayload, errSecurityMsg := security_service.LeftMessage(ctx, input.MessageID, callerID)
	if errSecurityMsg != nil {
		// Error already wrapped by security_service.LeftMessage; propagate it without wrapping again.
		return errSecurityMsg
	}

	callerMemberPayload, errSecurityMem := security_service.LeftMember(ctx, messagePayload.ConversationID, callerID)
	if errSecurityMem != nil {
		// Error already wrapped by security_service.LeftMember; propagate it without wrapping again.
		return errSecurityMem
	}
	if callerMemberPayload.Role < variables.MemberRoleNormal {
		return numan_error.NewForbidden(numan_error.CodeForbidden, "Accès refusé : vous ne faites pas partie de cette conversation.", nil)
	}

	// ── ÉTAPE 2 : VÉRIFICATION DE PRÉSENCE (IDEMPOTENCE L1) ─────────────────

	previousEmoji, errPrev := cache_service.GetUserReaction(ctx, messagePayload.ID, callerID)
	if errPrev != nil {
		numan_log.Warn(ctx).Err(errPrev).Int64("message_id", messagePayload.ID).Int64("user_id", callerID).Msg("Échec de lecture L1 de la réaction utilisateur")
	}
	if previousEmoji == "" {
		return nil // L'utilisateur n'avait pas réagi, ou la réaction a déjà été retirée
	}

	// ── ÉTAPE 3 : MISE À JOUR DES COMPTEURS (RAM L1 & WORKER BATCH) ─────────

	if errDec := cache_service.IncrementReactionCount(ctx, messagePayload.ID, previousEmoji, -1); errDec != nil {
		numan_log.Warn(ctx).Err(errDec).Int64("message_id", messagePayload.ID).Int64("user_id", callerID).Action(numan_log.ActionUpdate).Msg("Échec de décrémentation L1 de la réaction")
	}
	worker.RegisterMessageReaction(messagePayload.ID, previousEmoji, -1)

	if errDelReact := cache_service.DeleteUserReaction(ctx, messagePayload.ID, callerID); errDelReact != nil {
		numan_log.Warn(ctx).Err(errDelReact).Int64("message_id", messagePayload.ID).Int64("user_id", callerID).Action(numan_log.ActionDelete).Msg("Échec de suppression L1 de la réaction utilisateur")
	}

	// ── ÉTAPE 4 : PERSISTANCE ASYNCHRONE (WRITE-BEHIND) ─────────────────────

	reactionPayload := message_models.MessageReactionPayload{
		MessageID: messagePayload.ID,
		UserID:    callerID,
		// Le Worker n'a besoin que de ces clés primaires pour exécuter l'action DELETE
	}

	errQueue := redis.EnqueueDB(ctx, messagePayload.ID, messagePayload.ConversationID, redis.EntityMessageReaction, redis.ActionDelete, reactionPayload, redis.TargetAll)
	if errQueue != nil {
		// Error already wrapped by redis.EnqueueDB; propagate it without wrapping again.
		return errQueue
	}

	// ── ÉTAPE 5 : DIFFUSION TEMPS RÉEL (WEBSOCKETS) ─────────────────────────

	go func() {
		backgroundCtx := context.Background()
		reactionCountsMap, errCounts := cache_service.GetMessageReactionCounts(backgroundCtx, messagePayload.ID)
		if errCounts != nil {
			numan_log.Warn(backgroundCtx).Err(errCounts).Int64("conversation_id", messagePayload.ConversationID).Int64("message_id", messagePayload.ID).Msg("Échec de lecture L1 des compteurs de réactions pour le broadcast")
		}

		messageViewDto := message_models.MessageView{
			MessagePayload: messagePayload,
			ReactionCounts: reactionCountsMap,
		}

		errBroadcast := realtime_service.BroadcastToConversation(backgroundCtx, messagePayload.ConversationID, "message.unreacted", messageViewDto)
		if errBroadcast != nil {
			numan_log.Warn(backgroundCtx).Err(errBroadcast).Int64("conversation_id", messagePayload.ConversationID).Int64("message_id", messagePayload.ID).Msg("Échec de la diffusion WebSocket pour message.unreacted")
		}

		// SYNC LEDGER : Trigger granulaire pour la base SQLite des clients
		participantIDs := getParticipantIDsForLedgerSync(backgroundCtx, messagePayload.ConversationID)
		if errLedger := cache_service.RecordMessageMutation(backgroundCtx, messagePayload.ConversationID, messagePayload.ID, participantIDs); errLedger != nil {
			numan_log.Warn(backgroundCtx).Err(errLedger).Int64("conversation_id", messagePayload.ConversationID).Int64("message_id", messagePayload.ID).Action(numan_log.ActionSync).Msg("Échec d'enregistrement de mutation message dans le Sync Ledger")
		}
	}()

	return nil
}
