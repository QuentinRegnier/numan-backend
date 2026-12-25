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

	// ── ÉTAPE 1 : CONTRÔLE D'ACCÈS ET HIERARCHIE (BATCH L1) ─────────────────
	callerMemberPayload, errSecurity, targetMemberPayload, errTargetSecurity := resolveActiveCallerAndTargetMembers(ctx, input.ConversationID, callerID, input.TargetUserID)
	if errSecurity != nil {
		// Error already wrapped by security_service.LeftMember; propagate it without wrapping again.
		return member_models.DemoteMemberOutput{}, errSecurity
	}
	if callerMemberPayload.Role != variables.MemberRoleOwner {
		return member_models.DemoteMemberOutput{}, numan_error.NewForbidden(numan_error.CodeForbidden, "Seul le propriétaire peut destituer un administrateur.", nil)
	}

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

	// ── ÉTAPE 3 : APPLICATION DE LA DESTITUTION ─────────────────────────────
	targetMemberPayload.Role = variables.MemberRoleNormal
	targetMemberPayload.UpdatedAt = domain.NowMillis()

	if err := targetMemberPayload.Validate(); err != nil {
		// Error already wrapped by targetMemberPayload.Validate; propagate it without wrapping again.
		return member_models.DemoteMemberOutput{}, err
	}

	// ── ÉTAPE 4 : MISE À JOUR SYNCHRONE RAM L1 ──────────────────────────────
	if errSetObj := object_cache_service.SetMemberInObjectCache(ctx, targetMemberPayload); errSetObj != nil {
		numan_log.Warn(ctx).Err(errSetObj).Dep(numan_log.DepRedis).ConversationID(input.ConversationID).TargetUserID(targetMemberPayload.UserID).Action(numan_log.ActionUpdate).Msg("member_demote_object_cache_update_failed")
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
	if _, errSpeed := cache_service.UpdateMemberSpeedCacheWithTimestampForType(ctx, liteMemberRequest, variables.ConversationTypeGroup, false); errSpeed != nil {
		numan_log.Warn(ctx).Err(errSpeed).Dep(numan_log.DepRedis).ConversationID(input.ConversationID).TargetUserID(targetMemberPayload.UserID).Action(numan_log.ActionUpdate).Msg("member_demote_speed_cache_update_failed")
	}

	// ── ÉTAPE 5 : PERSISTANCE ASYNCHRONE (WRITE-BEHIND) ─────────────────────
	errQueue := redis.EnqueueDB(ctx, targetMemberPayload.ID, input.ConversationID, redis.EntityMembers, redis.ActionUpdate, targetMemberPayload, redis.TargetAll)
	if errQueue != nil {
		// Error already wrapped by redis.EnqueueDB; propagate it without wrapping again.
		return member_models.DemoteMemberOutput{}, errQueue
	}

	// ── ÉTAPE 6 : MESSAGE SYSTÈME ET DIFFUSION WEBSOCKET (ASYNCHRONE) ────────
	go func() {
		bgCtx := numan_log.DetachContext(ctx)

		callerUsername, targetUsername := resolveActorAndTargetUsernames(bgCtx, callerID, input.TargetUserID)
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
		if _, errSysMsg := message_service.CreateMessage(bgCtx, callerID, input.ConversationID, systemMessageInput, true); errSysMsg != nil {
			numan_log.Warn(bgCtx).Err(errSysMsg).ConversationID(input.ConversationID).TargetUserID(input.TargetUserID).Msg("member_demoted_system_message_failed")
		}

		errBroadcast := realtime_service.BroadcastToConversation(bgCtx, input.ConversationID, "member.demoted", targetMemberPayload)
		if errBroadcast != nil {
			numan_log.Warn(bgCtx).Err(errBroadcast).Dep(numan_log.DepWebSocket).ConversationID(input.ConversationID).TargetUserID(targetMemberPayload.UserID).Msg("member_demoted_ws_broadcast_failed")
		}
	}()

	// ── ÉTAPE 8 : MARQUAGE D'ACTIVITÉ (DIRTY FLAG) ──────────────────────────
	latestActivityTimestampMs := cache_service.TouchInboxActivity(ctx, callerID)

	return member_models.DemoteMemberOutput{
		InboxUpdateAt: latestActivityTimestampMs,
	}, nil
}
