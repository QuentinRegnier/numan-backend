package member_service

import (
	"context"
	"net/http"
	"sync"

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

	// ── ÉTAPE 1 : CONTRÔLE D'ACCÈS, CONVERSATION & IDENTITÉS EN PARALLÈLE ───
	var (
		callerMemberPayload member_models.MemberPayload
		errSecurity         error
		targetMemberPayload member_models.MemberPayload
		errTargetSecurity   error
		convPayload         conversation_models.ConversationPayload
		convFound           bool
		callerIdentity      cache_service.UserIdentity
		targetIdentity      cache_service.UserIdentity
		wgRead              sync.WaitGroup
	)
	wgRead.Add(2)
	go func() {
		defer wgRead.Done()
		callerMemberPayload, errSecurity, targetMemberPayload, errTargetSecurity, convPayload, convFound = ResolveActiveCallerAndTargetMembersForMutation(ctx, input.ConversationID, callerID, input.TargetUserID)
	}()
	go func() {
		defer wgRead.Done()
		callerIdentity, targetIdentity = ResolveActorAndTargetIdentities(ctx, callerID, input.TargetUserID)
	}()
	wgRead.Wait()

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
		SpeedCommunityDelta:       0,
		InboxActivityUserID:       callerID,
		TargetInboxActivityUserID: targetMemberPayload.UserID,
		Enqueue:                   &enqueueItem,
		WriteObjectMember:         true,
	})
	if errPipe != nil {
		return member_models.DemoteMemberOutput{}, numan_error.NewInternal(errPipe)
	}
	if writeRes.SpeedCacheErr != nil {
		numan_log.Warn(ctx).Err(writeRes.SpeedCacheErr).Dep(numan_log.DepRedis).ConversationID(input.ConversationID).TargetUserID(targetMemberPayload.UserID).Action(numan_log.ActionUpdate).Msg("member_demote_speed_cache_update_failed")
	}
	if writeRes.ObjectMemberErr != nil {
		numan_log.Warn(ctx).Err(writeRes.ObjectMemberErr).Dep(numan_log.DepRedis).ConversationID(input.ConversationID).TargetUserID(targetMemberPayload.UserID).Action(numan_log.ActionUpdate).Msg("member_demote_object_cache_update_failed")
	} else if !writeRes.WroteObjectMember {
		if errSetObj := object_cache_service.SetMemberInObjectCache(ctx, targetMemberPayload); errSetObj != nil {
			numan_log.Warn(ctx).Err(errSetObj).Dep(numan_log.DepRedis).ConversationID(input.ConversationID).TargetUserID(targetMemberPayload.UserID).Action(numan_log.ActionUpdate).Msg("member_demote_object_cache_update_failed")
		}
	}

	latestActivityTimestampMs := writeRes.NowMs
	if writeRes.InboxActivityErr != nil {
		numan_log.Warn(ctx).Err(writeRes.InboxActivityErr).Dep(numan_log.DepRedis).TargetUserID(callerID).Msg("inbox_activity_timestamp_update_failed")
		latestActivityTimestampMs = -1
	}

	if writeRes.EnqueueErr != nil {
		// Error already wrapped by EnqueueDB; propagate it without wrapping again.
		return member_models.DemoteMemberOutput{}, writeRes.EnqueueErr
	}

	// ── ÉTAPE 6 : MESSAGE SYSTÈME & DIFFUSION WEBSOCKET (ASYNCHRONES) ───────
	systemMessageInput := message_models.CreateMessageInput{
		MessageType: variables.MessageTypeSystem,
		Content:     "",
		Attachments: map[string]any{
			"sys_action": variables.SysActionMemberDemoted,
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
	if convFound && convPayload.ID != 0 {
		convPtr = &convPayload
	}
	message_service.CreateSystemMessagePreloadedWithConvType(ctx, callerID, input.ConversationID, systemMessageInput, callerMemberPayload, convPtr, &callerIdentity, true)

	go func(hasConv bool, convType int) {
		bgCtx := numan_log.DetachContext(ctx)
		var errBroadcast error
		if hasConv {
			errBroadcast = realtime_service.BroadcastToConversationWithTypeAndParticipants(bgCtx, input.ConversationID, convType, "member.demoted", targetMemberPayload, nil)
		} else {
			errBroadcast = realtime_service.BroadcastToConversation(bgCtx, input.ConversationID, "member.demoted", targetMemberPayload)
		}
		if errBroadcast != nil {
			numan_log.Warn(bgCtx).Err(errBroadcast).Dep(numan_log.DepWebSocket).ConversationID(input.ConversationID).TargetUserID(targetMemberPayload.UserID).Msg("member_demoted_ws_broadcast_failed")
		}
	}(convFound && convPayload.ID != 0, convPayload.Type)

	return member_models.DemoteMemberOutput{
		InboxUpdateAt: latestActivityTimestampMs,
	}, nil
}
