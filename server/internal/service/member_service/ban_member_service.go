package member_service

import (
	"context"
	"net/http"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/member_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/message_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/message_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/realtime_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/security_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// ############################################################################
// # SERVICE : BANNISSEMENT D'UN MEMBRE
// ############################################################################

// BanMember expulse et bannit définitivement un membre d'une conversation.
func BanMember(ctx context.Context, callerID int64, input member_models.BanMemberInput) (member_models.BanMemberOutput, error) {
	if callerID <= 0 {
		return member_models.BanMemberOutput{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'identifiant utilisateur est invalide.", nil)
	}
	if err := input.Validate(); err != nil {
		// Error already wrapped by input.Validate; propagate it without wrapping again.
		return member_models.BanMemberOutput{}, err
	}

	// ── ÉTAPE 1 : CONTRÔLE D'ACCÈS ET HIERARCHIE ────────────────────────────
	callerMemberPayload, errSecurity := security_service.LeftMember(ctx, input.ConversationID, callerID)
	if errSecurity != nil {
		// Error already wrapped by security_service.LeftMember; propagate it without wrapping again.
		return member_models.BanMemberOutput{}, errSecurity
	}
	if callerMemberPayload.Role < variables.MemberRoleAdmin {
		return member_models.BanMemberOutput{}, numan_error.NewForbidden(numan_error.CodeForbidden, "Vous devez être administrateur ou propriétaire pour bannir un membre.", nil)
	}

	targetMemberPayload, errTargetSecurity := security_service.LeftMember(ctx, input.ConversationID, input.TargetUserID)
	if errTargetSecurity != nil {
		// S'il est déjà banni (-2) ou s'il a déjà quitté (-1), LeftMember renvoie une erreur.
		if appErr, ok := numan_error.AsAppError(errTargetSecurity); ok && appErr.HTTPStatus >= http.StatusInternalServerError {
			// Error already wrapped by security_service.LeftMember; propagate it without wrapping again.
			return member_models.BanMemberOutput{}, errTargetSecurity
		}
		return member_models.BanMemberOutput{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'utilisateur ciblé n'est pas un membre actif de ce groupe.", nil)
	}

	// Validation de la hiérarchie : On ne peut pas bannir un supérieur ou un égal
	if callerMemberPayload.Role <= targetMemberPayload.Role {
		return member_models.BanMemberOutput{}, numan_error.NewForbidden(numan_error.CodeForbidden, "Vous ne pouvez pas bannir un membre de rang égal ou supérieur au vôtre.", nil)
	}

	// ── ÉTAPE 2 : CRÉATION DU MESSAGE SYSTÈME ET GEL TEMPOREL ───────────────
	callerUserLite, errCaller := cache_service.GetUserLite(ctx, callerID)
	targetUserLite, errTarget := cache_service.GetUserLite(ctx, input.TargetUserID)

	callerUsername := "Unknown User"
	if errCaller == nil {
		callerUsername = callerUserLite.Username
	}
	targetUsername := "Unknown User"
	if errTarget == nil {
		targetUsername = targetUserLite.Username
	}

	systemMessageInput := message_models.CreateMessageInput{
		MessageType: variables.MessageTypeSystem,
		Content:     "",
		Attachments: map[string]any{
			"sys_action": variables.SysActionMemberBanned,
			"actor": map[string]any{
				"id":       callerID,
				"username": callerUsername,
			},
			"target": map[string]any{
				"id":       input.TargetUserID,
				"username": targetUsername,
			},
		},
	}

	createMessageOutput, errCreateMsg := message_service.CreateMessage(ctx, callerID, input.ConversationID, systemMessageInput, true)

	// Détermination du plafond de gel (FrozenMessageID)
	frozenMessageID := createMessageOutput.MessageID
	if errCreateMsg != nil || createMessageOutput.MessageID == 0 {
		if errCreateMsg != nil {
			numan_log.Warn(ctx).Err(errCreateMsg).ConversationID(input.ConversationID).TargetUserID(input.TargetUserID).Msg("member_banned_system_message_failed")
		}
		// Fallback de sécurité : Si le message système échoue, on gèle sur le dernier message connu
		conversationPayload, errConvCache := object_cache_service.GetConversationFromObjectCache(ctx, input.ConversationID)
		if errConvCache != nil {
			numan_log.Warn(ctx).Err(errConvCache).Dep(numan_log.DepRedis).ConversationID(input.ConversationID).Msg("member_banned_conversation_cache_read_failed")
		}
		frozenMessageID = conversationPayload.LastMessageID
	}

	// ── ÉTAPE 3 : APPLICATION DU BANNISSEMENT ───────────────────────────────
	targetMemberPayload.Role = variables.MemberRoleBanned
	targetMemberPayload.FrozenMessageID = frozenMessageID
	targetMemberPayload.UpdatedAt = domain.NowMillis()

	if err := targetMemberPayload.Validate(); err != nil {
		// Error already wrapped by targetMemberPayload.Validate; propagate it without wrapping again.
		return member_models.BanMemberOutput{}, err
	}

	// ── ÉTAPE 4 : MISE À JOUR SYNCHRONE RAM L1 ──────────────────────────────
	if errSetObj := object_cache_service.SetMemberInObjectCache(ctx, targetMemberPayload); errSetObj != nil {
		numan_log.Warn(ctx).Err(errSetObj).Dep(numan_log.DepRedis).ConversationID(input.ConversationID).TargetUserID(targetMemberPayload.UserID).Action(numan_log.ActionUpdate).Msg("member_ban_object_cache_update_failed")
	}

	// Met à jour l'index Speed Cache (et retire implicitement le membre des listes de Fan-Out)
	liteMemberRequest := lite_models.MemberLiteRequest{
		ConversationID:    targetMemberPayload.ConversationID,
		UserID:            targetMemberPayload.UserID,
		Role:              targetMemberPayload.Role,
		Settings:          service.ToMemberSettingsLite(targetMemberPayload.Settings),
		UnreadCount:       targetMemberPayload.UnreadCount,
		FrozenMessageID:   targetMemberPayload.FrozenMessageID,
		LastReadMessageID: targetMemberPayload.LastReadMessageID,
		JoinedAt:          targetMemberPayload.JoinedAt,
	}
	if errSpeed := cache_service.UpdateMemberSpeedCache(ctx, liteMemberRequest); errSpeed != nil {
		numan_log.Warn(ctx).Err(errSpeed).Dep(numan_log.DepRedis).ConversationID(input.ConversationID).TargetUserID(targetMemberPayload.UserID).Action(numan_log.ActionUpdate).Msg("member_ban_speed_cache_update_failed")
	}

	if errIdx := cache_service.RemoveUserPublicCommunity(ctx, targetMemberPayload.UserID, input.ConversationID); errIdx != nil {
		numan_log.Warn(ctx).Err(errIdx).Dep(numan_log.DepRedis).ConversationID(input.ConversationID).TargetUserID(targetMemberPayload.UserID).Msg("member_ban_public_comm_index_remove_failed")
	}

	// ── ÉTAPE 5 : PERSISTANCE ASYNCHRONE (WRITE-BEHIND) ─────────────────────
	errQueue := redis.EnqueueDB(ctx, targetMemberPayload.ID, input.ConversationID, redis.EntityMembers, redis.ActionUpdate, targetMemberPayload, redis.TargetAll)
	if errQueue != nil {
		// Error already wrapped by redis.EnqueueDB; propagate it without wrapping again.
		return member_models.BanMemberOutput{}, errQueue
	}

	// ── ÉTAPE 6 : DIFFUSION WEBSOCKET (ASYNCHRONE) ──────────────────────────
	go func() {
		bgCtx := numan_log.DetachContext(ctx)
		errBroadcast := realtime_service.BroadcastToConversation(bgCtx, input.ConversationID, "member.banned", targetMemberPayload)
		if errBroadcast != nil {
			numan_log.Warn(bgCtx).Err(errBroadcast).Dep(numan_log.DepWebSocket).ConversationID(input.ConversationID).TargetUserID(targetMemberPayload.UserID).Msg("member_banned_ws_broadcast_failed")
		}
	}()

	// ── ÉTAPE 7 : MARQUAGE D'ACTIVITÉ (DIRTY FLAG) ──────────────────────────
	latestActivityTimestampMs := cache_service.TouchInboxActivity(ctx, callerID)

	return member_models.BanMemberOutput{
		InboxUpdateAt: latestActivityTimestampMs,
	}, nil
}
