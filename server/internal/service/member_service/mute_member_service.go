package member_service

import (
	"context"
	"sync"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/conversation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/member_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/message_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/mongo"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/message_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/moderation_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/realtime_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// ############################################################################
// # SERVICE : RESTRICTION TEMPORELLE (MUTE) D'UN MEMBRE
// ############################################################################

// MuteMember gère l'interdiction de parler pour un membre.
func MuteMember(ctx context.Context, callerID int64, input member_models.MuteMemberInput) error {
	if callerID <= 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'identifiant utilisateur est invalide.", nil)
	}
	if err := input.Validate(); err != nil {
		// Error already wrapped by input.Validate; propagate it without wrapping again.
		return err
	}

	// ── ÉTAPE 1 & 2 : CONTRÔLE D'ACCÈS, HIÉRARCHIE & CONVERSATION EN PARALLÈLE ─
	var (
		callerMemberPayload member_models.MemberPayload
		errCaller           error
		targetMemberPayload member_models.MemberPayload
		errTarget           error
		conversationPayload conversation_models.ConversationPayload
		errConvPg           error
		wgRead              sync.WaitGroup
	)
	wgRead.Add(2)
	go func() {
		defer wgRead.Done()
		callerMemberPayload, errCaller, targetMemberPayload, errTarget = resolveActiveCallerAndTargetMembers(ctx, input.ConversationID, callerID, input.TargetUserID)
	}()
	go func() {
		defer wgRead.Done()
		conv, errCache := object_cache_service.GetConversationFromObjectCache(ctx, input.ConversationID)
		if errCache == nil && conv.ID != 0 {
			conversationPayload = conv
			return
		}
		convMongo, errMongo := mongo.MongoGetConversation(ctx, input.ConversationID)
		if errMongo == nil && convMongo.ID != 0 {
			conversationPayload = convMongo
			if errSetConv := object_cache_service.SetConversationInObjectCache(ctx, convMongo); errSetConv != nil {
				numan_log.Warn(ctx).Err(errSetConv).Dep(numan_log.DepRedis).ConversationID(convMongo.ID).Action(numan_log.ActionHydrate).Msg("mute_conversation_cache_rehydrate_from_mongo_failed")
			}
			return
		}
		convPg, errPg := postgres.FuncGetConversation(ctx, input.ConversationID)
		if errPg != nil {
			errConvPg = errPg
			return
		}
		conversationPayload = convPg
		if convPg.ID != 0 {
			go func(c conversation_models.ConversationPayload) {
				bgCtx := numan_log.DetachContext(ctx)
				if errSync := redis.EnqueueDB(bgCtx, c.ID, c.ID, redis.EntityConversation, redis.ActionUpdate, c, redis.TargetMongo); errSync != nil {
					numan_log.Warn(bgCtx).Err(errSync).Dep(numan_log.DepRedis).ConversationID(c.ID).Action(numan_log.ActionSync).Msg("mute_conversation_mongo_rehydrate_enqueue_failed")
				}
			}(convPg)
			if errSetConv := object_cache_service.SetConversationInObjectCache(ctx, convPg); errSetConv != nil {
				numan_log.Warn(ctx).Err(errSetConv).Dep(numan_log.DepRedis).ConversationID(convPg.ID).Action(numan_log.ActionHydrate).Msg("mute_conversation_cache_rehydrate_from_postgres_failed")
			}
		}
	}()
	wgRead.Wait()

	if errCaller != nil {
		// Error already wrapped by security_service.LeftMember; propagate it without wrapping again.
		return errCaller
	}
	if callerMemberPayload.Role < variables.MemberRoleAdmin {
		return numan_error.NewForbidden(numan_error.CodeForbidden, "Seuls les administrateurs peuvent appliquer une restriction à un membre.", nil)
	}

	if errTarget != nil {
		// Error already wrapped by security_service.LeftMember; propagate it without wrapping again.
		return errTarget
	}

	// Un administrateur ne peut pas muter un autre administrateur ou un propriétaire.
	if targetMemberPayload.Role >= callerMemberPayload.Role {
		return numan_error.NewForbidden(numan_error.CodeForbidden, "Vous ne pouvez pas restreindre un membre de rang égal ou supérieur au vôtre.", nil)
	}

	if errConvPg != nil {
		// Error already wrapped by postgres.FuncGetConversation; propagate it without wrapping again.
		return errConvPg
	}

	if conversationPayload.ID == 0 {
		return numan_error.NewNotFound(numan_error.CodeNotFound, "Conversation introuvable ou inactive.", nil)
	}

	// Règle métier : Si le groupe est en mode "Admins Uniquement" (WritePermission = 1),
	// le membre standard n'a déjà pas le droit de parole, la sanction est inutile.
	if conversationPayload.Settings.WritePermission == 1 && targetMemberPayload.Role == variables.MemberRoleNormal {
		return numan_error.NewForbidden(numan_error.CodeForbidden, "Ce membre n'a déjà pas le droit de parole en raison des permissions actuelles du groupe.", nil)
	}

	// ── ÉTAPE 3 : APPLICATION DE LA PUNITION ────────────────────────────────
	nowMs := domain.NowMillis()
	targetMemberPayload.Settings.RestrictedUntil = input.RestrictedUntil
	targetMemberPayload.UpdatedAt = nowMs

	if err := targetMemberPayload.Validate(); err != nil {
		// Error already wrapped by targetMemberPayload.Validate; propagate it without wrapping again.
		return err
	}

	// ── ÉTAPE 4 & 5 : ÉCRITURES L1 + ENQUEUE + TRUST EN PARALLÈLE ──────────
	liteMember := lite_models.MemberLiteRequest{
		ConversationID:    targetMemberPayload.ConversationID,
		UserID:            targetMemberPayload.UserID,
		Role:              targetMemberPayload.Role,
		Settings:          service.ToMemberSettingsLite(targetMemberPayload.Settings),
		UnreadCount:       targetMemberPayload.UnreadCount,
		FrozenMessageID:   targetMemberPayload.FrozenMessageID,
		LastReadMessageID: targetMemberPayload.LastReadMessageID,
		JoinedAt:          targetMemberPayload.JoinedAt,
	}

	shouldPublishTrust := input.RestrictedUntil > nowMs
	var (
		errQueue error
		wgWrite  sync.WaitGroup
	)
	writeCount := 3
	if shouldPublishTrust {
		writeCount = 4
	}
	wgWrite.Add(writeCount)
	go func() {
		defer wgWrite.Done()
		if errSetObj := object_cache_service.SetMemberInObjectCache(ctx, targetMemberPayload); errSetObj != nil {
			numan_log.Warn(ctx).Err(errSetObj).Dep(numan_log.DepRedis).ConversationID(input.ConversationID).TargetUserID(targetMemberPayload.UserID).Action(numan_log.ActionUpdate).Msg("member_mute_object_cache_update_failed")
		}
	}()
	go func() {
		defer wgWrite.Done()
		if errSetLite := redis.ConvMembers.SetObjectCompositeInt64(ctx, input.ConversationID, input.TargetUserID, liteMember); errSetLite != nil {
			numan_log.Warn(ctx).Err(errSetLite).Dep(numan_log.DepRedis).ConversationID(input.ConversationID).TargetUserID(input.TargetUserID).Action(numan_log.ActionUpdate).Msg("member_mute_speed_cache_update_failed")
		}
	}()
	go func() {
		defer wgWrite.Done()
		errQueue = redis.EnqueueDB(ctx, targetMemberPayload.ID, input.ConversationID, redis.EntityMembers, redis.ActionUpdate, targetMemberPayload, redis.TargetAll)
	}()
	if shouldPublishTrust {
		go func() {
			defer wgWrite.Done()
			if errTrust := moderation_service.PublishTrustScoreEvent(
				ctx,
				input.TargetUserID,
				variables.TrustTriggerMutedInPublicComm,
				input.ConversationID,
				"Mute temporaire dans un salon ou communauté",
			); errTrust != nil {
				numan_log.Warn(ctx).Err(errTrust).Dep(numan_log.DepRedis).ConversationID(input.ConversationID).TargetUserID(input.TargetUserID).Msg("member_mute_trust_event_publish_failed")
			}
		}()
	}
	wgWrite.Wait()

	if errQueue != nil {
		// Error already wrapped by redis.EnqueueDB; propagate it without wrapping again.
		return errQueue
	}

	// ── ÉTAPE 6 : SYNC LEDGER + NOTIFICATION + MESSAGE SYSTÈME (1 GOROUTINE) ─
	convType := conversationPayload.Type
	go func(cID int64) {
		bgCtx := numan_log.DetachContext(ctx)

		// A. SYNC LEDGER (Trigger d'invalidation mutuelle)
		var syncTargetIDs []int64
		if participantsStringList, errMembers := redis.ConvParticipants.SMembers(bgCtx, cID); errMembers != nil {
			numan_log.Warn(bgCtx).Err(errMembers).Dep(numan_log.DepRedis).ConversationID(cID).Msg("member_mute_participants_cache_read_failed")
		} else {
			syncTargetIDs = pkg.ParseInt64List(participantsStringList)
			if errLedger := cache_service.RecordConversationMutation(bgCtx, cID, syncTargetIDs); errLedger != nil {
				numan_log.Warn(bgCtx).Err(errLedger).Dep(numan_log.DepRedis).ConversationID(cID).Action(numan_log.ActionSync).Msg("member_mute_sync_ledger_record_failed")
			}
		}

		// B. Diffusion temps réel de la pénalité (réutilise convType et syncTargetIDs)
		if errBroadcast := realtime_service.BroadcastToConversationWithTypeAndParticipants(bgCtx, cID, convType, "member.muted", targetMemberPayload, syncTargetIDs); errBroadcast != nil {
			numan_log.Warn(bgCtx).Err(errBroadcast).Dep(numan_log.DepWebSocket).ConversationID(cID).TargetUserID(input.TargetUserID).Msg("member_muted_ws_broadcast_failed")
		}

		// C. Message Système pour historique
		callerUsername, targetUsername := resolveActorAndTargetUsernames(bgCtx, callerID, input.TargetUserID)

		systemMessageInput := message_models.CreateMessageInput{
			ConversationID: cID,
			MessageType:    variables.MessageTypeSystem,
			Content:        "",
			Attachments: map[string]any{
				"sys_action": variables.SysActionMemberMuted,
				"actor": map[string]any{
					"id":       callerID,
					"username": callerUsername,
				},
				"target": map[string]any{
					"id":       input.TargetUserID,
					"username": targetUsername,
				},
				"metadata": map[string]any{
					"restricted_until": input.RestrictedUntil,
				},
			},
		}

		// By-pass du mode lecture-seule pour l'Admin s'il était lui-même restreint (isInternal = true)
		if _, errSysMsg := message_service.CreateMessage(bgCtx, callerID, cID, systemMessageInput, true); errSysMsg != nil {
			numan_log.Warn(bgCtx).Err(errSysMsg).ConversationID(cID).TargetUserID(input.TargetUserID).Msg("member_muted_system_message_failed")
		}
	}(input.ConversationID)

	return nil
}
