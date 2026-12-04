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
// # SERVICE : DESTITUTION D'UN ADMINISTRATEUR (DEMOTE)
// ############################################################################

// DemoteMember rétrograde un administrateur au rang de membre standard (Rôle = 0).
func DemoteMember(ctx context.Context, callerID int64, input member_models.DemoteMemberInput) (member_models.DemoteMemberOutput, error) {
	if callerID <= 0 {
		return member_models.DemoteMemberOutput{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'identifiant utilisateur est invalide.", nil)
	}
	if err := input.Validate(); err != nil {
		// Error already wrapped by input.Validate; propagate it without wrapping again.
		return member_models.DemoteMemberOutput{}, err
	}

	// ── ÉTAPE 1 : CONTRÔLE D'ACCÈS ET HIERARCHIE ────────────────────────────
	callerMemberPayload, errSecurity := security_service.LeftMember(ctx, input.ConversationID, callerID)
	if errSecurity != nil {
		// Error already wrapped by security_service.LeftMember; propagate it without wrapping again.
		return member_models.DemoteMemberOutput{}, errSecurity
	}
	if callerMemberPayload.Role != variables.MemberRoleOwner {
		return member_models.DemoteMemberOutput{}, numan_error.NewForbidden(numan_error.CodeForbidden, "Seul le propriétaire peut destituer un administrateur.", nil)
	}

	targetMemberPayload, errTargetSecurity := security_service.LeftMember(ctx, input.ConversationID, input.TargetUserID)
	if errTargetSecurity != nil {
		if appErr, ok := numan_error.AsAppError(errTargetSecurity); ok && appErr.HTTPStatus >= http.StatusInternalServerError {
			// Error already wrapped by security_service.LeftMember; propagate it without wrapping again.
			return member_models.DemoteMemberOutput{}, errTargetSecurity
		}
		return member_models.DemoteMemberOutput{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'utilisateur ciblé n'est pas un membre actif de ce groupe.", nil)
	}

	// ── ÉTAPE 2 : RÈGLES MÉTIER ET IDEMPOTENCE ──────────────────────────────
	if targetMemberPayload.Role == variables.MemberRoleNormal {
		return member_models.DemoteMemberOutput{}, nil // Déjà membre normal, réussite silencieuse
	}
	if targetMemberPayload.Role == variables.MemberRoleOwner {
		return member_models.DemoteMemberOutput{}, numan_error.NewForbidden(numan_error.CodeForbidden, "Impossible de destituer le propriétaire. Transférez d'abord la propriété.", nil)
	}

	// ── ÉTAPE 3 : MESSAGE SYSTÈME DE NOTIFICATION ───────────────────────────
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
			"sys_action": variables.SysActionMemberDemoted,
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
	if _, errSysMsg := message_service.CreateMessage(ctx, callerID, input.ConversationID, systemMessageInput, true); errSysMsg != nil {
		numan_log.Warn(ctx).Err(errSysMsg).Int64("conversation_id", input.ConversationID).Int64("target_user_id", input.TargetUserID).Msg("Échec de création du message système member.demoted")
	}

	// ── ÉTAPE 4 : APPLICATION DE LA DESTITUTION ─────────────────────────────
	targetMemberPayload.Role = variables.MemberRoleNormal
	targetMemberPayload.UpdatedAt = domain.NowMillis()

	if err := targetMemberPayload.Validate(); err != nil {
		// Error already wrapped by targetMemberPayload.Validate; propagate it without wrapping again.
		return member_models.DemoteMemberOutput{}, err
	}

	// ── ÉTAPE 5 : MISE À JOUR SYNCHRONE RAM L1 ──────────────────────────────
	if errSetObj := object_cache_service.SetMemberInObjectCache(ctx, targetMemberPayload); errSetObj != nil {
		numan_log.Warn(ctx).Err(errSetObj).Int64("conversation_id", input.ConversationID).Int64("user_id", targetMemberPayload.UserID).Action(numan_log.ActionUpdate).Msg("Échec de mise à jour L1 Object Cache du membre destitué")
	}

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
		numan_log.Warn(ctx).Err(errSpeed).Int64("conversation_id", input.ConversationID).Int64("user_id", targetMemberPayload.UserID).Action(numan_log.ActionUpdate).Msg("Échec de mise à jour L1 Speed Cache du membre destitué")
	}

	// ── ÉTAPE 6 : PERSISTANCE ASYNCHRONE (WRITE-BEHIND) ─────────────────────
	errQueue := redis.EnqueueDB(ctx, targetMemberPayload.ID, input.ConversationID, redis.EntityMembers, redis.ActionUpdate, targetMemberPayload, redis.TargetAll)
	if errQueue != nil {
		// Error already wrapped by redis.EnqueueDB; propagate it without wrapping again.
		return member_models.DemoteMemberOutput{}, errQueue
	}

	// ── ÉTAPE 7 : DIFFUSION WEBSOCKET (ASYNCHRONE) ──────────────────────────
	go func() {
		bgCtx := context.Background()
		errBroadcast := realtime_service.BroadcastToConversation(bgCtx, input.ConversationID, "member.demoted", targetMemberPayload)
		if errBroadcast != nil {
			numan_log.Warn(bgCtx).Err(errBroadcast).Int64("conversation_id", input.ConversationID).Int64("user_id", targetMemberPayload.UserID).Msg("Échec de diffusion WebSocket pour la destitution")
		}
	}()

	// ── ÉTAPE 8 : MARQUAGE D'ACTIVITÉ (DIRTY FLAG) ──────────────────────────
	latestActivityTimestampMs := cache_service.TouchInboxActivity(ctx, callerID)

	return member_models.DemoteMemberOutput{
		InboxUpdateAt: latestActivityTimestampMs,
	}, nil
}
