package message_service

import (
	"context"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/message_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/realtime_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/security_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/QuentinRegnier/numan-backend/server/internal/worker"
)

// ############################################################################
// # SERVICE : AJOUTER OU MODIFIER UNE RÉACTION (EMOJI)
// ############################################################################

// ReactToMessage gère l'ajout ou la modification d'une réaction sur un message via le Hash Cache L1.
func ReactToMessage(ctx context.Context, callerID int64, input message_models.ReactMessageInput) error {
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

	sanitizedEmoji := pkg.CleanStr(input.Reaction)

	// ── ÉTAPE 2 : VÉRIFICATION IDEMPOTENCE (RAM L1) ─────────────────────────

	previousEmoji, errPrev := cache_service.GetUserReaction(ctx, messagePayload.ID, callerID)
	if errPrev != nil {
		numan_log.Warn(ctx).Err(errPrev).Int64("message_id", messagePayload.ID).Int64("user_id", callerID).Msg("Échec de lecture L1 de la réaction précédente")
	}
	if previousEmoji == sanitizedEmoji {
		return nil // Idempotence : L'utilisateur a cliqué sur le même emoji, succès silencieux.
	}

	// ── ÉTAPE 3 : AUTORISATION DES NOUVEAUX TYPES DE RÉACTIONS ──────────────
	if !messagePayload.AllowNewReactions {
		reactionCountsMap, errReaction := cache_service.GetMessageReactionCounts(ctx, messagePayload.ID)
		if errReaction != nil {
			// Error already wrapped by cache_service.GetMessageReactionCounts; propagate it without wrapping again.
			return errReaction
		}
		count, exists := reactionCountsMap[sanitizedEmoji]
		if !exists || count <= 0 {
			return numan_error.NewForbidden(numan_error.CodeForbidden, "You cannot add new types of reactions to this specific message.", nil)
		}
	}

	// ── ÉTAPE 4 : APPLICATION DU DELTA (RAM L1 & WORKER BATCH) ──────────────

	// Si l'utilisateur avait une ancienne réaction, on la décrémente d'abord.
	if previousEmoji != "" {
		if errDec := cache_service.IncrementReactionCount(ctx, messagePayload.ID, previousEmoji, -1); errDec != nil {
			numan_log.Warn(ctx).Err(errDec).Int64("message_id", messagePayload.ID).Int64("user_id", callerID).Action(numan_log.ActionUpdate).Msg("Échec de décrémentation L1 de l'ancienne réaction")
		}
		worker.RegisterMessageReaction(messagePayload.ID, previousEmoji, -1)
	}

	// Incrémentation de la nouvelle réaction
	if errInc := cache_service.IncrementReactionCount(ctx, messagePayload.ID, sanitizedEmoji, 1); errInc != nil {
		numan_log.Warn(ctx).Err(errInc).Int64("message_id", messagePayload.ID).Int64("user_id", callerID).Action(numan_log.ActionUpdate).Msg("Échec d'incrémentation L1 de la réaction")
	}
	worker.RegisterMessageReaction(messagePayload.ID, sanitizedEmoji, 1)

	// Sauvegarde de l'état personnel de l'utilisateur
	if errSetReact := cache_service.SetUserReaction(ctx, messagePayload.ID, callerID, sanitizedEmoji); errSetReact != nil {
		numan_log.Warn(ctx).Err(errSetReact).Int64("message_id", messagePayload.ID).Int64("user_id", callerID).Action(numan_log.ActionUpdate).Msg("Échec de sauvegarde L1 de la réaction utilisateur")
	}

	// ── ÉTAPE 5 : PERSISTANCE ASYNCHRONE (WRITE-BEHIND) ─────────────────────

	reactionPayload := message_models.MessageReactionPayload{
		ID:        pkg.GenerateID(),
		MessageID: messagePayload.ID,
		UserID:    callerID,
		Reaction:  sanitizedEmoji,
		CreatedAt: domain.NowMillis(),
	}

	if err := reactionPayload.Validate(); err != nil {
		// Error already wrapped by reactionPayload.Validate; propagate it without wrapping again.
		return err
	}

	// L'ActionCreate déclenchera un UPSERT côté Worker grâce à la contrainte UNIQUE SQL (message_id, user_id)
	errQueue := redis.EnqueueDB(ctx, reactionPayload.ID, messagePayload.ConversationID, redis.EntityMessageReaction, redis.ActionCreate, reactionPayload, redis.TargetAll)
	if errQueue != nil {
		// Error already wrapped by redis.EnqueueDB; propagate it without wrapping again.
		return errQueue
	}

	// ── ÉTAPE 6 : DIFFUSION TEMPS RÉEL (WEBSOCKETS) ─────────────────────────

	go func() {
		backgroundCtx := context.Background()
		reactionCountsMap, errCounts := cache_service.GetMessageReactionCounts(backgroundCtx, messagePayload.ID)
		if errCounts != nil {
			numan_log.Warn(backgroundCtx).Err(errCounts).Int64("conversation_id", messagePayload.ConversationID).Int64("message_id", messagePayload.ID).Msg("Échec de lecture L1 des compteurs de réactions pour le broadcast")
		}

		messageViewDto := message_models.MessageView{
			MessagePayload: messagePayload,
			ReactionCounts: reactionCountsMap,
			// UserReaction n'est pas envoyé en broadcast (spécifique à chaque client)
		}

		errBroadcast := realtime_service.BroadcastToConversation(backgroundCtx, messagePayload.ConversationID, "message.reacted", messageViewDto)
		if errBroadcast != nil {
			numan_log.Warn(backgroundCtx).Err(errBroadcast).Int64("conversation_id", messagePayload.ConversationID).Int64("message_id", messagePayload.ID).Msg("Échec de la diffusion WebSocket pour message.reacted")
		}

		// SYNC LEDGER : Trigger granulaire pour mettre à jour la base SQLite des clients
		participantIDs := getParticipantIDsForLedgerSync(backgroundCtx, messagePayload.ConversationID)
		if errLedger := cache_service.RecordMessageMutation(backgroundCtx, messagePayload.ConversationID, messagePayload.ID, participantIDs); errLedger != nil {
			numan_log.Warn(backgroundCtx).Err(errLedger).Int64("conversation_id", messagePayload.ConversationID).Int64("message_id", messagePayload.ID).Action(numan_log.ActionSync).Msg("Échec d'enregistrement de mutation message dans le Sync Ledger")
		}
	}()

	return nil
}
