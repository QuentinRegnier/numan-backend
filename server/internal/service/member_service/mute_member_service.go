package member_service

import (
	"context"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/conversation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/member_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/message_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/moderation_models"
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
	"github.com/QuentinRegnier/numan-backend/server/internal/service/realtime_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	json "github.com/goccy/go-json"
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

	// ── ÉTAPE 1 & 2 : CONTRÔLE D'ACCÈS, HIÉRARCHIE & CONVERSATION (1 RTT L1) ─
	callerMemberPayload, errCaller, targetMemberPayload, errTarget, conversationPayload, convFound := ResolveActiveCallerAndTargetMembersForMutation(
		ctx,
		input.ConversationID,
		callerID,
		input.TargetUserID,
	)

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

	// Repli L2 -> L3 pour la conversation uniquement en cas de miss L1
	if !convFound {
		convMongo, errMongo := mongo.MongoGetConversation(ctx, input.ConversationID)
		if errMongo == nil && convMongo.ID != 0 {
			conversationPayload = convMongo
			if errSetConv := object_cache_service.SetConversationInObjectCache(ctx, convMongo); errSetConv != nil {
				numan_log.Warn(ctx).Err(errSetConv).Dep(numan_log.DepRedis).ConversationID(convMongo.ID).Action(numan_log.ActionHydrate).Msg("mute_conversation_cache_rehydrate_from_mongo_failed")
			}
		} else {
			convPg, errPg := postgres.FuncGetConversation(ctx, input.ConversationID)
			if errPg != nil {
				// Error already wrapped by postgres.FuncGetConversation; propagate it without wrapping again.
				return errPg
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
		}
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

	// ── ÉTAPE 4 & 5 : ÉCRITURES L1 + ENQUEUE + TRUST FUSIONNÉES EN 1 RTT ────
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

	var (
		workerQueueKey     string
		workerQueuePayload []byte
	)
	if input.RestrictedUntil > nowMs && input.TargetUserID > 0 {
		evt := moderation_models.TrustScoreEventPayload{
			EventID:      pkg.GenerateID(),
			UserID:       input.TargetUserID,
			EventType:    variables.TrustTriggerMutedInPublicComm,
			TargetID:     input.ConversationID,
			Reason:       "Mute temporaire dans un salon ou communauté",
			OccurredAtMs: nowMs,
		}
		if errVal := evt.Validate(); errVal != nil {
			numan_log.Warn(ctx).Err(errVal).Dep(numan_log.DepRedis).ConversationID(input.ConversationID).TargetUserID(input.TargetUserID).Msg("member_mute_trust_event_publish_failed")
		} else if payloadBytes, errMarshal := json.Marshal(evt); errMarshal != nil {
			numan_log.Warn(ctx).Err(errMarshal).Dep(numan_log.DepRedis).ConversationID(input.ConversationID).TargetUserID(input.TargetUserID).Msg("member_mute_trust_event_publish_failed")
		} else {
			workerQueueKey = variables.WorkerQueueTrustScore
			workerQueuePayload = payloadBytes
		}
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
		MemberPayload:      targetMemberPayload,
		MemberLite:         liteMember,
		UpdateParticipants: false,
		Enqueue:            &enqueueItem,
		WorkerQueueKey:     workerQueueKey,
		WorkerQueuePayload: workerQueuePayload,
		WriteObjectMember:  true,
	})
	if errPipe != nil {
		if writeRes.EnqueueErr != nil {
			// Error already wrapped by EnqueueDB; propagate it without wrapping again.
			return writeRes.EnqueueErr
		}
		return numan_error.NewInternal(errPipe)
	}
	if writeRes.SpeedCacheErr != nil {
		numan_log.Warn(ctx).Err(writeRes.SpeedCacheErr).Dep(numan_log.DepRedis).ConversationID(input.ConversationID).TargetUserID(targetMemberPayload.UserID).Action(numan_log.ActionUpdate).Msg("member_mute_speed_cache_update_failed")
	}
	if writeRes.ObjectMemberErr != nil {
		numan_log.Warn(ctx).Err(writeRes.ObjectMemberErr).Dep(numan_log.DepRedis).ConversationID(input.ConversationID).TargetUserID(targetMemberPayload.UserID).Action(numan_log.ActionUpdate).Msg("member_mute_object_cache_update_failed")
	} else if !writeRes.WroteObjectMember {
		if errSetObj := object_cache_service.SetMemberInObjectCache(ctx, targetMemberPayload); errSetObj != nil {
			numan_log.Warn(ctx).Err(errSetObj).Dep(numan_log.DepRedis).ConversationID(input.ConversationID).TargetUserID(targetMemberPayload.UserID).Action(numan_log.ActionUpdate).Msg("member_mute_object_cache_update_failed")
		}
	}

	if writeRes.EnqueueErr != nil {
		// Error already wrapped by EnqueueDB; propagate it without wrapping again.
		return writeRes.EnqueueErr
	}

	// ── ÉTAPE 6 : SYNC LEDGER + NOTIFICATION + MESSAGE SYSTÈME (ASYNCHRONE) ─
	convCopy := conversationPayload
	callerMemberCopy := callerMemberPayload
	targetMemberCopy := targetMemberPayload
	go func(cID int64) {
		bgCtx := numan_log.DetachContext(ctx)

		// A. SYNC LEDGER : O(1) acteur+cible en communauté publique (mode Twitch), fan-out complet en groupe privé.
		if convCopy.Type == variables.ConversationTypeCommunityPub {
			affected := [2]int64{callerID, input.TargetUserID}
			if errLedger := cache_service.RecordConversationMutation(bgCtx, cID, affected[:]); errLedger != nil {
				numan_log.Warn(bgCtx).Err(errLedger).Dep(numan_log.DepRedis).ConversationID(cID).Action(numan_log.ActionSync).Msg("member_mute_sync_ledger_record_failed")
			}
		} else if errLedger := cache_service.RecordConversationMutationForConversation(bgCtx, cID); errLedger != nil {
			numan_log.Warn(bgCtx).Err(errLedger).Dep(numan_log.DepRedis).ConversationID(cID).Action(numan_log.ActionSync).Msg("member_mute_sync_ledger_record_failed")
		}

		// B. Diffusion temps réel de la pénalité (Mode Twitch sans SMEMBERS pour communautés)
		if errBroadcast := realtime_service.BroadcastToConversationWithTypeAndParticipants(bgCtx, cID, convCopy.Type, "member.muted", targetMemberCopy, nil); errBroadcast != nil {
			numan_log.Warn(bgCtx).Err(errBroadcast).Dep(numan_log.DepWebSocket).ConversationID(cID).TargetUserID(input.TargetUserID).Msg("member_muted_ws_broadcast_failed")
		}

		// C. Message Système pour historique (préchargé : callerMember, conv, callerIdentity)
		callerIdentity, targetIdentity := ResolveActorAndTargetIdentities(bgCtx, callerID, input.TargetUserID)

		systemMessageInput := message_models.CreateMessageInput{
			ConversationID: cID,
			MessageType:    variables.MessageTypeSystem,
			Content:        "",
			Attachments: map[string]any{
				"sys_action": variables.SysActionMemberMuted,
				"actor": map[string]any{
					"id":       callerID,
					"username": callerIdentity.Username,
				},
				"target": map[string]any{
					"id":       input.TargetUserID,
					"username": targetIdentity.Username,
				},
				"metadata": map[string]any{
					"restricted_until": input.RestrictedUntil,
				},
			},
		}

		// By-pass du mode lecture-seule pour l'Admin s'il était lui-même restreint (isInternal = true)
		message_service.CreateSystemMessagePreloadedWithConvType(bgCtx, callerID, cID, systemMessageInput, callerMemberCopy, &convCopy, &callerIdentity, true)
	}(input.ConversationID)

	return nil
}
