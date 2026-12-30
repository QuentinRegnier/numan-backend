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
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/message_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/realtime_service"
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
		callerMemberPayload, errSecurity, targetMemberPayload, errTargetSecurity, convPayload, convFound = resolveActiveCallerAndTargetMembersForMutation(ctx, input.ConversationID, callerID, input.TargetUserID)
	}()
	go func() {
		defer wgRead.Done()
		callerIdentity, targetIdentity = resolveActorAndTargetIdentities(ctx, callerID, input.TargetUserID)
	}()
	wgRead.Wait()

	if errSecurity != nil {
		// Error already wrapped by security_service.LeftMember; propagate it without wrapping again.
		return member_models.BanMemberOutput{}, errSecurity
	}
	if callerMemberPayload.Role < variables.MemberRoleAdmin {
		return member_models.BanMemberOutput{}, numan_error.NewForbidden(numan_error.CodeForbidden, "Vous devez être administrateur ou propriétaire pour bannir un membre.", nil)
	}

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

	// ── ÉTAPE 2 : PRÉPARATION DU MESSAGE SYSTÈME ET GEL TEMPOREL ────────────
	preMsgID := pkg.GenerateID()

	// Détermination du plafond de gel (FrozenMessageID) en O(1) grâce à l'ID pré-généré
	frozenMessageID := preMsgID

	// ── ÉTAPE 3 : APPLICATION DU BANNISSEMENT ───────────────────────────────
	targetMemberPayload.Role = variables.MemberRoleBanned
	targetMemberPayload.FrozenMessageID = frozenMessageID
	targetMemberPayload.UpdatedAt = domain.NowMillis()

	if err := targetMemberPayload.Validate(); err != nil {
		// Error already wrapped by targetMemberPayload.Validate; propagate it without wrapping again.
		return member_models.BanMemberOutput{}, err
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

	isPotentiallyPublicCommunity := !convFound || convPayload.Type == variables.ConversationTypeCommunityPub
	speedCommunityDelta := 0
	if isPotentiallyPublicCommunity {
		speedCommunityDelta = -1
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
		MemberPayload:       targetMemberPayload,
		MemberLite:          liteMemberRequest,
		UpdateParticipants:  true,
		Active:              false,
		SpeedCommunityDelta: speedCommunityDelta,
		RemovePublicComm:    isPotentiallyPublicCommunity,
		InboxActivityUserID: callerID,
		Enqueue:             &enqueueItem,
		WriteObjectMember:   true,
	})
	if errPipe != nil {
		return member_models.BanMemberOutput{}, numan_error.NewInternal(errPipe)
	}
	if writeRes.SpeedCacheErr != nil {
		numan_log.Warn(ctx).Err(writeRes.SpeedCacheErr).Dep(numan_log.DepRedis).ConversationID(input.ConversationID).TargetUserID(targetMemberPayload.UserID).Action(numan_log.ActionUpdate).Msg("member_ban_speed_cache_update_failed")
	}
	if writeRes.PublicCommErr != nil {
		numan_log.Warn(ctx).Err(writeRes.PublicCommErr).Dep(numan_log.DepRedis).ConversationID(input.ConversationID).TargetUserID(targetMemberPayload.UserID).Msg("member_ban_public_comm_index_remove_failed")
	}
	if writeRes.ObjectMemberErr != nil {
		numan_log.Warn(ctx).Err(writeRes.ObjectMemberErr).Dep(numan_log.DepRedis).ConversationID(input.ConversationID).TargetUserID(targetMemberPayload.UserID).Action(numan_log.ActionUpdate).Msg("member_ban_object_cache_update_failed")
	} else if !writeRes.WroteObjectMember {
		if errSetObj := object_cache_service.SetMemberInObjectCache(ctx, targetMemberPayload); errSetObj != nil {
			numan_log.Warn(ctx).Err(errSetObj).Dep(numan_log.DepRedis).ConversationID(input.ConversationID).TargetUserID(targetMemberPayload.UserID).Action(numan_log.ActionUpdate).Msg("member_ban_object_cache_update_failed")
		}
	}

	latestActivityTimestampMs := writeRes.NowMs
	if writeRes.InboxActivityErr != nil {
		numan_log.Warn(ctx).Err(writeRes.InboxActivityErr).Dep(numan_log.DepRedis).TargetUserID(callerID).Msg("inbox_activity_timestamp_update_failed")
		latestActivityTimestampMs = -1
	}

	if writeRes.EnqueueErr != nil {
		// Error already wrapped by EnqueueDB; propagate it without wrapping again.
		return member_models.BanMemberOutput{}, writeRes.EnqueueErr
	}

	// ── ÉTAPE 6 : MESSAGE SYSTÈME & DIFFUSION WEBSOCKET (ASYNCHRONES) ───────
	systemMessageInput := message_models.CreateMessageInput{
		MessageType: variables.MessageTypeSystem,
		Content:     "",
		Attachments: map[string]any{
			"sys_action": variables.SysActionMemberBanned,
			"actor": map[string]any{
				"id":       callerID,
				"username": callerIdentity.Username,
			},
			"target": map[string]any{
				"id":       input.TargetUserID,
				"username": targetIdentity.Username,
			},
		},
		PreGeneratedMessageID: preMsgID,
	}

	var convPtr *conversation_models.ConversationPayload
	if convFound && convPayload.ID != 0 {
		convPtr = &convPayload
	}
	message_service.CreateSystemMessagePreloadedWithConvType(ctx, callerID, input.ConversationID, systemMessageInput, callerMemberPayload, convPtr, &callerIdentity, true)

	// NL-11 : Invalidation de l'aperçu 4-avatars + incrément de révision conv_members_rev
	cache_service.InvalidateConvAvatarPreview(ctx, input.ConversationID)
	cache_service.BumpConvDomainRevision(ctx, input.ConversationID, cache_service.DomainRevConvMembers, nil)

	go func(hasConv bool, convType int) {
		bgCtx := numan_log.DetachContext(ctx)
		var errBroadcast error
		if hasConv {
			errBroadcast = realtime_service.BroadcastToConversationWithTypeAndParticipants(bgCtx, input.ConversationID, convType, "member.banned", targetMemberPayload, nil)
		} else {
			errBroadcast = realtime_service.BroadcastToConversation(bgCtx, input.ConversationID, "member.banned", targetMemberPayload)
		}
		if errBroadcast != nil {
			numan_log.Warn(bgCtx).Err(errBroadcast).Dep(numan_log.DepWebSocket).ConversationID(input.ConversationID).TargetUserID(targetMemberPayload.UserID).Msg("member_banned_ws_broadcast_failed")
		}
	}(convFound && convPayload.ID != 0, convPayload.Type)

	return member_models.BanMemberOutput{
		InboxUpdateAt: latestActivityTimestampMs,
	}, nil
}
