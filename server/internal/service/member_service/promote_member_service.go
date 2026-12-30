package member_service

import (
	"context"
	"net/http"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/conversation_models"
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

	// ── ÉTAPE 1 : CONTRÔLE D'ACCÈS DU DÉCIDEUR, CIBLE & CONVERSATION (BATCH L1) ──
	callerMemberPayload, errSecurity, targetMemberPayload, errTargetSecurity, convPayload, convFound := ResolveActiveCallerAndTargetMembersForMutation(ctx, input.ConversationID, callerID, input.TargetUserID)
	if errSecurity != nil {
		// Error already wrapped by security_service.LeftMember; propagate it without wrapping again.
		return member_models.PromoteMemberOutput{}, errSecurity
	}

	if callerMemberPayload.Role != variables.MemberRoleOwner {
		return member_models.PromoteMemberOutput{}, numan_error.NewForbidden(numan_error.CodeForbidden, "Seul le propriétaire actuel peut promouvoir un membre.", nil)
	}

	// ── ÉTAPE 2 : VÉRIFICATION DE LA CIBLE ET IDEMPOTENCE ───────────────────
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

	// ── ÉTAPE 3 : APPLICATION DE LA PROMOTION ───────────────────────────────

	targetMemberPayload.Role = variables.MemberRoleAdmin
	targetMemberPayload.UpdatedAt = domain.NowMillis()

	if err := targetMemberPayload.Validate(); err != nil {
		// Error already wrapped by targetMemberPayload.Validate; propagate it without wrapping again.
		return member_models.PromoteMemberOutput{}, err
	}

	// ── ÉTAPE 4 & 5 : ÉCRITURES L1 + ENQUEUE + ACTIVITY FUSIONNÉES EN 1 RTT ─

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

	enqueueItem := redis.EnqueueItem{
		ID:           targetMemberPayload.ID,
		PartitionKey: input.ConversationID,
		Entity:       redis.EntityMembers,
		Action:       redis.ActionUpdate,
		Data:         targetMemberPayload,
		Target:       redis.TargetAll,
	}

	writeRes, errPipe := cache_service.ApplyMemberMutationCoreCacheAndEnqueue(ctx, cache_service.MemberMutationWriteOpts{
		MemberPayload:             targetMemberPayload,
		MemberLite:                liteMemberRequest,
		UpdateParticipants:        true,
		Active:                    true,
		InboxActivityUserID:       callerID,
		TargetInboxActivityUserID: targetMemberPayload.UserID,
		Enqueue:                   &enqueueItem,
		WriteObjectMember:         true,
	})
	if errPipe != nil {
		if writeRes.EnqueueErr != nil {
			// Error already wrapped by EnqueueDB; propagate it without wrapping again.
			return member_models.PromoteMemberOutput{}, writeRes.EnqueueErr
		}
		return member_models.PromoteMemberOutput{}, numan_error.NewInternal(errPipe)
	}

	if writeRes.ObjectMemberErr != nil {
		numan_log.Warn(ctx).Err(writeRes.ObjectMemberErr).Dep(numan_log.DepRedis).ConversationID(input.ConversationID).TargetUserID(targetMemberPayload.UserID).Action(numan_log.ActionUpdate).Msg("member_promote_object_cache_update_failed")
	} else if !writeRes.WroteObjectMember {
		if errSetObj := object_cache_service.SetMemberInObjectCache(ctx, targetMemberPayload); errSetObj != nil {
			numan_log.Warn(ctx).Err(errSetObj).Dep(numan_log.DepRedis).ConversationID(input.ConversationID).TargetUserID(targetMemberPayload.UserID).Action(numan_log.ActionUpdate).Msg("member_promote_object_cache_update_failed")
		}
	}
	if writeRes.SpeedCacheErr != nil {
		numan_log.Warn(ctx).Err(writeRes.SpeedCacheErr).Dep(numan_log.DepRedis).ConversationID(input.ConversationID).TargetUserID(targetMemberPayload.UserID).Action(numan_log.ActionUpdate).Msg("member_promote_speed_cache_update_failed")
	}

	latestActivityTimestampMs := writeRes.NowMs
	if writeRes.InboxActivityErr != nil {
		numan_log.Warn(ctx).Err(writeRes.InboxActivityErr).Dep(numan_log.DepRedis).TargetUserID(callerID).Msg("inbox_activity_timestamp_update_failed")
		latestActivityTimestampMs = -1
	}

	if writeRes.EnqueueErr != nil {
		// Error already wrapped by EnqueueDB; propagate it without wrapping again.
		return member_models.PromoteMemberOutput{}, writeRes.EnqueueErr
	}

	// ── ÉTAPE 6 : MESSAGE SYSTÈME ET DIFFUSION WEBSOCKET (ASYNCHRONE) ────────

	hasConv := convFound && convPayload.ID != 0
	var convCopy conversation_models.ConversationPayload
	if hasConv {
		convCopy = convPayload
	}

	go func(hasConv bool, conv conversation_models.ConversationPayload) {
		bgCtx := numan_log.DetachContext(ctx)

		callerIdentity, targetIdentity := ResolveActorAndTargetIdentities(bgCtx, callerID, input.TargetUserID)
		systemMessageInput := message_models.CreateMessageInput{
			MessageType: variables.MessageTypeSystem,
			Content:     "",
			Attachments: map[string]any{
				"sys_action": variables.SysActionMemberPromoted,
				"actor": map[string]any{
					"id":       callerID,
					"username": callerIdentity.Username,
				},
				"target": map[string]any{
					"id":       input.TargetUserID,
					"username": targetIdentity.Username,
				},
			},
		}

		var convPtr *conversation_models.ConversationPayload
		if hasConv {
			convPtr = &conv
		}
		message_service.CreateSystemMessagePreloadedWithConvType(bgCtx, callerID, input.ConversationID, systemMessageInput, callerMemberPayload, convPtr, &callerIdentity, true)

		var errBroadcast error
		if hasConv {
			errBroadcast = realtime_service.BroadcastToConversationWithTypeAndParticipants(bgCtx, input.ConversationID, conv.Type, "member.promoted", targetMemberPayload, nil)
		} else {
			errBroadcast = realtime_service.BroadcastToConversation(bgCtx, input.ConversationID, "member.promoted", targetMemberPayload)
		}
		if errBroadcast != nil {
			numan_log.Warn(bgCtx).Err(errBroadcast).Dep(numan_log.DepWebSocket).ConversationID(input.ConversationID).TargetUserID(targetMemberPayload.UserID).Msg("member_promoted_ws_broadcast_failed")
		}
	}(hasConv, convCopy)

	return member_models.PromoteMemberOutput{
		InboxUpdateAt: latestActivityTimestampMs,
	}, nil
}
