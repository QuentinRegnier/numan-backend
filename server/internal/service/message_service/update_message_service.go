package message_service

import (
	"context"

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
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// ############################################################################
// # SERVICE : MISE À JOUR D'UN MESSAGE TEXTE (ÉDITION)
// ############################################################################

// UpdateMessage gère la modification d'un message texte existant.
func UpdateMessage(ctx context.Context, callerID int64, input message_models.UpdateMessageInput) (message_models.UpdateMessageOutput, error) {
	if callerID <= 0 {
		return message_models.UpdateMessageOutput{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'identifiant utilisateur est invalide.", nil)
	}
	if err := input.Validate(); err != nil {
		// Error already wrapped by input.Validate; propagate it without wrapping again.
		return message_models.UpdateMessageOutput{}, err
	}

	// ── ÉTAPE 1 : CONTRÔLE D'ACCÈS ZERO-TRUST (CASCADE L1->L2->L3) ──────────

	messagePayload, errSecurity := security_service.LeftMessage(ctx, input.MessageID, callerID)
	if errSecurity != nil {
		// Error already wrapped by security_service.LeftMessage; propagate it without wrapping again.
		return message_models.UpdateMessageOutput{}, errSecurity
	}

	// ── ÉTAPE 2 : RÈGLES MÉTIER STRICTES ────────────────────────────────────

	if messagePayload.MessageType != variables.MessageTypeText {
		return message_models.UpdateMessageOutput{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Seul un message de type texte classique peut être modifié.", nil)
	}

	cleanedContent := pkg.CleanStr(input.Content)
	if cleanedContent == "" {
		return message_models.UpdateMessageOutput{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Le message ne peut pas être vide.", nil)
	}

	// ── ÉTAPE 3 : APPLICATION DES MODIFICATIONS ─────────────────────────────

	messagePayload.Content = cleanedContent
	messagePayload.UpdatedAt = domain.NowMillis()

	if err := messagePayload.Validate(); err != nil {
		// Error already wrapped by messagePayload.Validate; propagate it without wrapping again.
		return message_models.UpdateMessageOutput{}, err
	}

	// ── ÉTAPE 4 : MISE À JOUR IMMÉDIATE L1 (OBJECT CACHE) ───────────────────

	if errSetMsg := object_cache_service.SetMessageInObjectCache(ctx, messagePayload); errSetMsg != nil {
		numan_log.Warn(ctx).Err(errSetMsg).Int64("message_id", messagePayload.ID).Int64("conversation_id", messagePayload.ConversationID).Action(numan_log.ActionUpdate).Msg("Échec de la mise à jour L1 du message dans l'Object Cache")
	}

	// ── ÉTAPE 5 : PERSISTANCE ASYNCHRONE (WRITE-BEHIND) ─────────────────────

	// PartitionKey = msg.ConversationID pour garantir l'ordre chronologique des opérations sur cette conversation
	errQueue := redis.EnqueueDB(ctx, messagePayload.ID, messagePayload.ConversationID, redis.EntityMessage, redis.ActionUpdate, messagePayload, redis.TargetAll)
	if errQueue != nil {
		// Error already wrapped by redis.EnqueueDB; propagate it without wrapping again.
		return message_models.UpdateMessageOutput{}, errQueue
	}
	compliance_service.RecordLCENEvent(ctx, callerID, 0, compliance_models.LCENActionUpdate, compliance_models.LCENEntityMessage, messagePayload.ID)

	// ── ÉTAPE 6 : DIFFUSION TEMPS RÉEL (ASYNCHRONE) ─────────────────────────

	go func() {
		backgroundCtx := context.Background()

		errBroadcast := realtime_service.BroadcastToConversation(backgroundCtx, messagePayload.ConversationID, "message.updated", messagePayload)
		if errBroadcast != nil {
			numan_log.Warn(backgroundCtx).Err(errBroadcast).Int64("conversation_id", messagePayload.ConversationID).Int64("message_id", messagePayload.ID).Msg("Échec de la diffusion WebSocket pour message.updated")
		}

		// SYNC LEDGER (Trigger granulaire)
		participantIDs := getParticipantIDsForLedgerSync(backgroundCtx, messagePayload.ConversationID)
		if errLedger := cache_service.RecordMessageMutation(backgroundCtx, messagePayload.ConversationID, messagePayload.ID, participantIDs); errLedger != nil {
			numan_log.Warn(backgroundCtx).Err(errLedger).Int64("conversation_id", messagePayload.ConversationID).Int64("message_id", messagePayload.ID).Action(numan_log.ActionSync).Msg("Échec d'enregistrement de mutation message dans le Sync Ledger")
		}
	}()

	// ── ÉTAPE 7 : MARQUAGE D'ACTIVITÉ (DIRTY FLAG) ──────────────────────────

	latestActivityTimestampMs := cache_service.TouchInboxActivity(ctx, callerID)

	return message_models.UpdateMessageOutput{
		InboxUpdateAt: latestActivityTimestampMs,
	}, nil
}
