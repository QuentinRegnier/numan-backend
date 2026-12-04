package conversation_service

import (
	"context"
	"net/http"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/conversation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/realtime_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/security_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// ############################################################################
// # SERVICE : ACCUSÉ DE LECTURE (WATERMARK ET REMISE À ZÉRO)
// ############################################################################

// MarkConversationAsRead remet à zéro le compteur de messages non-lus,
// avance le curseur de lecture d'un participant et émet l'événement WebSocket.
func MarkConversationAsRead(ctx context.Context, callerID int64, conversationID int64) (conversation_models.ReadReceiptOutput, error) {
	if callerID <= 0 {
		return conversation_models.ReadReceiptOutput{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'identifiant utilisateur est invalide.", nil)
	}
	if err := (&conversation_models.ReadReceiptInput{ConversationID: conversationID}).Validate(); err != nil {
		// Error already wrapped by ReadReceiptInput.Validate; propagate it without wrapping again.
		return conversation_models.ReadReceiptOutput{}, err
	}

	// ── ÉTAPE 1 : CONTRÔLE D'ACCÈS ZERO-TRUST ────────────────────────────────
	memberPayload, errSecurity := security_service.LeftMember(ctx, conversationID, callerID)
	if errSecurity != nil {
		// Error already wrapped by security_service.LeftMember; propagate it without wrapping again.
		return conversation_models.ReadReceiptOutput{}, errSecurity
	}

	// ── ÉTAPE 2 : RÉCUPÉRATION L1 DU DERNIER MESSAGE ─────────────────────────
	conversationPayload, errConv := object_cache_service.GetConversationFromObjectCache(ctx, conversationID)
	if errConv != nil {
		if appErr, ok := numan_error.AsAppError(errConv); ok && appErr.HTTPStatus >= http.StatusInternalServerError {
			// Error already wrapped by object_cache_service.GetConversationFromObjectCache; propagate it without wrapping again.
			return conversation_models.ReadReceiptOutput{}, errConv
		}
		return conversation_models.ReadReceiptOutput{}, numan_error.NewNotFound(numan_error.CodeNotFound, "Conversation introuvable.", nil)
	}
	if conversationPayload.ID == 0 {
		return conversation_models.ReadReceiptOutput{}, numan_error.NewNotFound(numan_error.CodeNotFound, "Conversation introuvable.", nil)
	}

	hasChangedSomething := false

	// A. Remise à zéro des messages non lus
	if memberPayload.UnreadCount > 0 {
		memberPayload.UnreadCount = 0
		hasChangedSomething = true
	}

	// B. Avancement du curseur de lecture (Watermark)
	// Règle métier : On avance toujours, on ne recule jamais.
	if conversationPayload.LastMessageID > memberPayload.LastReadMessageID {
		memberPayload.LastReadMessageID = conversationPayload.LastMessageID
		hasChangedSomething = true

		// ENREGISTREMENT INSTANTANÉ DANS LE HASH REDIS L1 (O(1))
		if errWatermark := cache_service.SetWatermarkInSpeedCache(ctx, conversationID, callerID, conversationPayload.LastMessageID); errWatermark != nil {
			numan_log.Warn(ctx).Err(errWatermark).Int64("conv_id", conversationID).Int64("user_id", callerID).Msg("Échec d'enregistrement du watermark dans le Speed Cache")
		}
	}

	// ── ÉTAPE 3 : SAUVEGARDE ET PERSISTANCE (Seulement en cas de mutation) ──
	if hasChangedSomething {
		memberPayload.UpdatedAt = domain.NowMillis()

		if errSetMem := object_cache_service.SetMemberInObjectCache(ctx, memberPayload); errSetMem != nil {
			numan_log.Warn(ctx).Err(errSetMem).Int64("conv_id", conversationID).Int64("user_id", callerID).Msg("Échec de mise en cache L1 du membre lors du marquage de lecture")
		}
		if errResetUnread := cache_service.ResetMemberUnreadCountInSpeedCache(ctx, conversationID, callerID, conversationPayload.LastMessageID); errResetUnread != nil {
			numan_log.Warn(ctx).Err(errResetUnread).Int64("conv_id", conversationID).Int64("user_id", callerID).Msg("Échec de réinitialisation des non-lus dans le Speed Cache")
		}

		errQueue := redis.EnqueueDB(ctx, memberPayload.ID, conversationID, redis.EntityMembers, redis.ActionUpdate, memberPayload, redis.TargetAll)
		if errQueue != nil {
			numan_log.Error(ctx).Err(errQueue).Int64("user_id", callerID).Msg("Échec du Write-Behind pour la remise à zéro des non-lus")
			// Pas de retour d'erreur HTTP pour ne pas bloquer l'UX de l'utilisateur
		}
	}

	// ── ÉTAPE 4 : BROADCAST ET VIDEUR (CAPPING DE GROUPE) ───────────────────
	userSettingsPayload, errSettings := object_cache_service.GetUserSettingsCascade(ctx, callerID)

	// Autorisation de vie privée : "SendReadReceipts"
	if errSettings == nil && userSettingsPayload.Privacy.SendReadReceipts {

		// LE VIDEUR (CAPPING) : Vérification O(1) de la taille du groupe
		activeParticipantCount, errCard := redis.ConvParticipants.SCard(ctx, conversationID)
		if errCard != nil {
			numan_log.Warn(ctx).Err(errCard).Int64("conv_id", conversationID).Msg("Échec de vérification du nombre de participants avant diffusion conversation.read")
		} else if activeParticipantCount <= int64(variables.MaxActiveParticipantsForBroadcast) {
			// Règle d'infrastructure : on bloque le broadcast si > 50 membres
			// pour prévenir la saturation réseau (Tempête d'acquittements / ACK Storm).
			websocketPayload := map[string]any{
				"conversation_id":      conversationID,
				"user_id":              callerID,
				"last_read_message_id": memberPayload.LastReadMessageID,
			}

			if errBroadcast := realtime_service.BroadcastToConversation(ctx, conversationID, "conversation.read", websocketPayload); errBroadcast != nil {
				numan_log.Warn(ctx).Err(errBroadcast).Int64("conv_id", conversationID).Int64("user_id", callerID).Msg("Échec de diffusion WebSocket conversation.read")
			}
		}
	}

	// ── ÉTAPE 5 : MARQUAGE D'ACTIVITÉ (DIRTY FLAG) ──────────────────────────
	// On marque l'activité même sans changement, car ce signal prouve la présence active
	// de l'utilisateur sur l'écran de messagerie, ce qui repousse le mode "Dormant" algorithmique.
	latestActivityTimestampMs := cache_service.TouchInboxActivity(ctx, callerID)

	return conversation_models.ReadReceiptOutput{
		InboxUpdateAt: latestActivityTimestampMs,
	}, nil
}
