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
// # SERVICE : PROMOTION D'UN MEMBRE (ADMINISTRATION)
// ############################################################################

// PromoteMember promeut un membre standard au rang d'administrateur (Rôle = 1).
func PromoteMember(ctx context.Context, callerID int64, input member_models.PromoteMemberInput) (member_models.PromoteMemberOutput, error) {
	if callerID <= 0 {
		return member_models.PromoteMemberOutput{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'identifiant utilisateur est invalide.", nil)
	}
	if err := input.Validate(); err != nil {
		// Error already wrapped by input.Validate; propagate it without wrapping again.
		return member_models.PromoteMemberOutput{}, err
	}

	// ── ÉTAPE 1 : CONTRÔLE D'ACCÈS DU DÉCIDEUR (PROPRIÉTAIRE) ───────────────

	callerMemberPayload, errSecurity := security_service.LeftMember(ctx, input.ConversationID, callerID)
	if errSecurity != nil {
		// Error already wrapped by security_service.LeftMember; propagate it without wrapping again.
		return member_models.PromoteMemberOutput{}, errSecurity
	}

	if callerMemberPayload.Role != variables.MemberRoleOwner {
		return member_models.PromoteMemberOutput{}, numan_error.NewForbidden(numan_error.CodeForbidden, "Seul le propriétaire actuel peut promouvoir un membre.", nil)
	}

	// ── ÉTAPE 2 : VÉRIFICATION DE LA CIBLE ET IDEMPOTENCE ───────────────────

	targetMemberPayload, errTargetSecurity := security_service.LeftMember(ctx, input.ConversationID, input.TargetUserID)
	if errTargetSecurity != nil {
		if appErr, ok := numan_error.AsAppError(errTargetSecurity); ok && appErr.HTTPStatus >= http.StatusInternalServerError {
			// Error already wrapped by security_service.LeftMember; propagate it without wrapping again.
			return member_models.PromoteMemberOutput{}, errTargetSecurity
		}
		return member_models.PromoteMemberOutput{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'utilisateur ciblé n'est pas un membre actif de ce groupe.", nil)
	}

	// Idempotence absolue : Si le membre est déjà Admin (1) ou Propriétaire (2), on ignore silencieusement.
	if targetMemberPayload.Role >= variables.MemberRoleAdmin {
		return member_models.PromoteMemberOutput{}, nil
	}

	// ── ÉTAPE 3 : NOTIFICATION SYSTÈME DANS LE FLUX DE DISCUSSION ───────────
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
			"sys_action": variables.SysActionMemberPromoted,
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
		numan_log.Warn(ctx).Err(errSysMsg).ConversationID(input.ConversationID).TargetUserID(input.TargetUserID).Msg("member_promoted_system_message_failed")
	}

	// ── ÉTAPE 4 : APPLICATION DE LA PROMOTION ───────────────────────────────

	targetMemberPayload.Role = variables.MemberRoleAdmin
	targetMemberPayload.UpdatedAt = domain.NowMillis()

	if err := targetMemberPayload.Validate(); err != nil {
		// Error already wrapped by targetMemberPayload.Validate; propagate it without wrapping again.
		return member_models.PromoteMemberOutput{}, err
	}

	// ── ÉTAPE 5 : MISE À JOUR SYNCHRONE (OBJECT ET SPEED CACHE L1) ──────────

	if errSetObj := object_cache_service.SetMemberInObjectCache(ctx, targetMemberPayload); errSetObj != nil {
		numan_log.Warn(ctx).Err(errSetObj).Dep(numan_log.DepRedis).ConversationID(input.ConversationID).TargetUserID(targetMemberPayload.UserID).Action(numan_log.ActionUpdate).Msg("member_promote_object_cache_update_failed")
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
		numan_log.Warn(ctx).Err(errSpeed).Dep(numan_log.DepRedis).ConversationID(input.ConversationID).TargetUserID(targetMemberPayload.UserID).Action(numan_log.ActionUpdate).Msg("member_promote_speed_cache_update_failed")
	}

	// ── ÉTAPE 6 : PERSISTANCE ASYNCHRONE (WRITE-BEHIND) ─────────────────────

	errQueue := redis.EnqueueDB(ctx, targetMemberPayload.ID, input.ConversationID, redis.EntityMembers, redis.ActionUpdate, targetMemberPayload, redis.TargetAll)
	if errQueue != nil {
		// Error already wrapped by redis.EnqueueDB; propagate it without wrapping again.
		return member_models.PromoteMemberOutput{}, errQueue
	}

	// ── ÉTAPE 7 : DIFFUSION WEBSOCKET (ASYNCHRONE) ──────────────────────────

	go func() {
		bgCtx := numan_log.DetachContext(ctx)
		errBroadcast := realtime_service.BroadcastToConversation(bgCtx, input.ConversationID, "member.promoted", targetMemberPayload)
		if errBroadcast != nil {
			numan_log.Warn(bgCtx).Err(errBroadcast).Dep(numan_log.DepWebSocket).ConversationID(input.ConversationID).TargetUserID(targetMemberPayload.UserID).Msg("member_promoted_ws_broadcast_failed")
		}
	}()

	// ── ÉTAPE 8 : MARQUAGE D'ACTIVITÉ (DIRTY FLAG) ──────────────────────────

	latestActivityTimestampMs := cache_service.TouchInboxActivity(ctx, callerID)

	return member_models.PromoteMemberOutput{
		InboxUpdateAt: latestActivityTimestampMs,
	}, nil
}
