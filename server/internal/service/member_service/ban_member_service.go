package member_service

import (
	"context"
	"net/http"
	"sync"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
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

	// ── ÉTAPE 1 : CONTRÔLE D'ACCÈS, HIERARCHIE & USERNAMES EN PARALLÈLE ─────
	var (
		callerMemberPayload member_models.MemberPayload
		errSecurity         error
		targetMemberPayload member_models.MemberPayload
		errTargetSecurity   error
		callerUsername      string
		targetUsername      string
		wgRead              sync.WaitGroup
	)
	wgRead.Add(2)
	go func() {
		defer wgRead.Done()
		callerMemberPayload, errSecurity, targetMemberPayload, errTargetSecurity = resolveActiveCallerAndTargetMembers(ctx, input.ConversationID, callerID, input.TargetUserID)
	}()
	go func() {
		defer wgRead.Done()
		callerUsername, targetUsername = resolveActorAndTargetUsernames(ctx, callerID, input.TargetUserID)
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

	// ── ÉTAPE 2 : CRÉATION DU MESSAGE SYSTÈME (ASYNCHRONE) ET GEL TEMPOREL ──
	preMsgID := pkg.GenerateID()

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
		PreGeneratedMessageID: preMsgID,
	}

	message_service.CreateSystemMessageAsyncPreloaded(ctx, callerID, input.ConversationID, systemMessageInput, callerMemberPayload)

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

	// ── ÉTAPE 4 & 5 : ÉCRITURES L1 + ENQUEUE + ACTIVITY EN PARALLÈLE ────────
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

	var (
		errQueue                  error
		latestActivityTimestampMs int64
		wgWrite                   sync.WaitGroup
	)
	wgWrite.Add(5)
	go func() {
		defer wgWrite.Done()
		if errSetObj := object_cache_service.SetMemberInObjectCache(ctx, targetMemberPayload); errSetObj != nil {
			numan_log.Warn(ctx).Err(errSetObj).Dep(numan_log.DepRedis).ConversationID(input.ConversationID).TargetUserID(targetMemberPayload.UserID).Action(numan_log.ActionUpdate).Msg("member_ban_object_cache_update_failed")
		}
	}()
	go func() {
		defer wgWrite.Done()
		// Met à jour l'index Speed Cache (et retire implicitement le membre des listes de Fan-Out).
		// targetMemberPayload a déjà été vérifié comme actif (Role >= MemberRoleNormal) ci-dessus.
		if errSpeed := cache_service.UpdateMemberSpeedCacheKnownActive(ctx, liteMemberRequest, true); errSpeed != nil {
			numan_log.Warn(ctx).Err(errSpeed).Dep(numan_log.DepRedis).ConversationID(input.ConversationID).TargetUserID(targetMemberPayload.UserID).Action(numan_log.ActionUpdate).Msg("member_ban_speed_cache_update_failed")
		}
	}()
	go func() {
		defer wgWrite.Done()
		if errIdx := cache_service.RemoveUserPublicCommunity(ctx, targetMemberPayload.UserID, input.ConversationID); errIdx != nil {
			numan_log.Warn(ctx).Err(errIdx).Dep(numan_log.DepRedis).ConversationID(input.ConversationID).TargetUserID(targetMemberPayload.UserID).Msg("member_ban_public_comm_index_remove_failed")
		}
	}()
	go func() {
		defer wgWrite.Done()
		errQueue = redis.EnqueueDB(ctx, targetMemberPayload.ID, input.ConversationID, redis.EntityMembers, redis.ActionUpdate, targetMemberPayload, redis.TargetAll)
	}()
	go func() {
		defer wgWrite.Done()
		latestActivityTimestampMs = cache_service.TouchInboxActivity(ctx, callerID)
	}()
	wgWrite.Wait()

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

	return member_models.BanMemberOutput{
		InboxUpdateAt: latestActivityTimestampMs,
	}, nil
}
