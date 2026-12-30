package conversation_service

import (
	"context"
	"net/http"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/conversation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/member_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/realtime_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/security_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// ############################################################################
// # SERVICE : QUITTER UNE CONVERSATION (OU SUPPRIMER UN MP)
// ############################################################################

// LeaveConversation gère la suppression locale (MP) et le départ (Groupe/Communauté),
// incluant le transfert de propriété obligatoire pour l'Owner.
func LeaveConversation(ctx context.Context, callerID int64, input conversation_models.LeaveConversationInput) (conversation_models.LeaveConversationOutput, error) {
	if callerID <= 0 {
		return conversation_models.LeaveConversationOutput{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'identifiant utilisateur est invalide.", nil)
	}
	if err := input.Validate(); err != nil {
		// Error already wrapped by input.Validate; propagate it without wrapping again.
		return conversation_models.LeaveConversationOutput{}, err
	}

	// ── ÉTAPE 1 : CONTRÔLE D'ACCÈS ET LECTURE BATCH L1 (1 RTT Single-Tier) ──
	l1Ctx := cache_service.LoadLeaveConversationL1Context(ctx, input.ConversationID, callerID)

	var (
		memberPayload      member_models.MemberPayload
		memberFromFallback bool
		memberFromPostgres bool
	)
	if l1Ctx.MemberOK {
		if l1Ctx.Member.Role < variables.MemberRoleNormal {
			return conversation_models.LeaveConversationOutput{}, numan_error.NewForbidden(numan_error.CodeForbidden, "Accès refusé : vous êtes banni ou ne faites plus partie de cette conversation.", nil)
		}
		memberPayload = l1Ctx.Member
	} else {
		var errSecurity error
		memberPayload, memberFromPostgres, errSecurity = security_service.LeftMemberSkipL1NoHeal(ctx, input.ConversationID, callerID)
		if errSecurity != nil {
			// Error already wrapped by security_service.LeftMemberSkipL1NoHeal; propagate it without wrapping again.
			return conversation_models.LeaveConversationOutput{}, errSecurity
		}
		memberFromFallback = true
	}

	if !l1Ctx.ConvOK {
		if memberFromFallback {
			security_service.HealMemberCaches(ctx, memberPayload, memberFromPostgres)
		}
		if l1Ctx.ConvErr != nil {
			if appErr, ok := numan_error.AsAppError(l1Ctx.ConvErr); ok && appErr.HTTPStatus >= http.StatusInternalServerError {
				return conversation_models.LeaveConversationOutput{}, l1Ctx.ConvErr
			}
		}
		return conversation_models.LeaveConversationOutput{}, numan_error.NewNotFound(numan_error.CodeNotFound, "Impossible de charger les détails de la conversation.", nil)
	}
	conversationPayload := l1Ctx.Conversation

	// ── ÉTAPE 2 : GESTION DU PROPRIÉTAIRE (GROUPES & COMMUNAUTÉS) ───────────
	activeParticipantCount := l1Ctx.ActiveParticipantCount
	if l1Ctx.ParticipantCountErr != nil {
		numan_log.Warn(ctx).Err(l1Ctx.ParticipantCountErr).Dep(numan_log.DepRedis).ConversationID(input.ConversationID).Msg("leave_conversation_participants_count_failed")
	}

	var (
		enqueueStack    [3]redis.EnqueueItem
		enqueueItems    = enqueueStack[:0]
		hasNewOwner     bool
		newOwnerPayload member_models.MemberPayload
	)

	nowMs := domain.NowMillis()

	if conversationPayload.Type > variables.ConversationTypeDirect && memberPayload.Role == variables.MemberRoleOwner && activeParticipantCount > 1 {
		if input.NewOwnerID == 0 {
			if memberFromFallback {
				security_service.HealMemberCaches(ctx, memberPayload, memberFromPostgres)
			}
			return conversation_models.LeaveConversationOutput{}, numan_error.NewForbidden(numan_error.CodeForbidden, "Vous devez impérativement transférer la propriété à un administrateur avant de quitter le groupe.", nil)
		}

		candidateOwner, errOwnerSecurity := security_service.LeftMember(ctx, input.ConversationID, input.NewOwnerID)
		if errOwnerSecurity != nil {
			if memberFromFallback {
				security_service.HealMemberCaches(ctx, memberPayload, memberFromPostgres)
			}
			if appErr, ok := numan_error.AsAppError(errOwnerSecurity); ok && appErr.HTTPStatus >= http.StatusInternalServerError {
				// Error already wrapped by security_service.LeftMember; propagate it without wrapping again.
				return conversation_models.LeaveConversationOutput{}, errOwnerSecurity
			}
			return conversation_models.LeaveConversationOutput{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Le nouveau propriétaire désigné doit être un administrateur actif du groupe.", nil)
		}
		if candidateOwner.Role != variables.MemberRoleAdmin {
			if memberFromFallback {
				security_service.HealMemberCaches(ctx, memberPayload, memberFromPostgres)
			}
			return conversation_models.LeaveConversationOutput{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Le nouveau propriétaire désigné doit être un administrateur actif du groupe.", nil)
		}

		// Promotion du successeur
		candidateOwner.Role = variables.MemberRoleOwner
		candidateOwner.UpdatedAt = nowMs
		newOwnerPayload = candidateOwner
		hasNewOwner = true

		enqueueItems = append(enqueueItems, redis.EnqueueItem{
			ID:           newOwnerPayload.ID,
			PartitionKey: input.ConversationID,
			Entity:       redis.EntityMembers,
			Action:       redis.ActionUpdate,
			Data:         newOwnerPayload,
			Target:       redis.TargetAll,
		})
	}

	// ── ÉTAPE 3 & 5 : DÉPART (SOFT DELETE) + EXTINCTION + WRITE-BEHIND (1 RTT) ─
	memberPayload.Role = variables.MemberRoleLeft
	memberPayload.UpdatedAt = nowMs

	enqueueItems = append(enqueueItems, redis.EnqueueItem{
		ID:           memberPayload.ID,
		PartitionKey: input.ConversationID,
		Entity:       redis.EntityMembers,
		Action:       redis.ActionUpdate,
		Data:         memberPayload,
		Target:       redis.TargetAll,
	})

	isPublicCommunity := conversationPayload.Type == variables.ConversationTypeCommunityPub
	isExtinction := activeParticipantCount <= 1
	var oldPinSlot int
	if isExtinction {
		if conversationPayload.Type == variables.ConversationTypeDirect {
			conversationPayload.State = variables.ConversationStatePrivateDelete
		} else {
			conversationPayload.State = variables.ConversationStateGroupDelete
		}
		if isPublicCommunity {
			oldPinSlot = conversationPayload.PinSlot
			conversationPayload.PinSlot = 0
		}
		conversationPayload.UpdatedAt = nowMs

		enqueueItems = append(enqueueItems, redis.EnqueueItem{
			ID:           conversationPayload.ID,
			PartitionKey: conversationPayload.ID,
			Entity:       redis.EntityConversation,
			Action:       redis.ActionUpdate,
			Data:         conversationPayload,
			Target:       redis.TargetAll,
		})
	}

	writeOut := cache_service.ApplyLeaveConversationCachesAndEnqueue(ctx, cache_service.LeaveConversationWriteInput{
		ConvID:                input.ConversationID,
		UserID:                callerID,
		NowMs:                 nowMs,
		MemberPayload:         memberPayload,
		HasNewOwner:           hasNewOwner,
		NewOwnerPayload:       newOwnerPayload,
		IsPublicCommunity:     isPublicCommunity,
		UpdateSpeedCommunity:  l1Ctx.ShouldUpdateSpeedCommunity,
		SpeedCommunityPayload: l1Ctx.UpdatedSpeedCommunity,
		IsExtinction:          isExtinction,
		ExtinctionConvPayload: conversationPayload,
		ExtinctionLang:        conversationPayload.Lang,
		ExtinctionOldPinSlot:  oldPinSlot,
		EnqueueItems:          enqueueItems,
	})

	if writeOut.NewOwnerObjectErr != nil {
		numan_log.Warn(ctx).Err(writeOut.NewOwnerObjectErr).Dep(numan_log.DepRedis).ConversationID(input.ConversationID).TargetUserID(newOwnerPayload.UserID).Msg("leave_conversation_new_owner_cache_update_failed")
	}
	if writeOut.MemberObjectErr != nil {
		numan_log.Warn(ctx).Err(writeOut.MemberObjectErr).Dep(numan_log.DepRedis).ConversationID(input.ConversationID).Msg("leave_conversation_member_object_cache_update_failed")
	}
	if writeOut.SpeedCommunityErr != nil {
		numan_log.Warn(ctx).Err(writeOut.SpeedCommunityErr).Dep(numan_log.DepRedis).ConversationID(input.ConversationID).Msg("speed_community_member_count_update_failed")
	}
	if writeOut.SpeedCacheErr != nil {
		numan_log.Warn(ctx).Err(writeOut.SpeedCacheErr).Dep(numan_log.DepRedis).ConversationID(memberPayload.ConversationID).Msg("leave_conversation_member_speed_cache_remove_failed")
	}
	if writeOut.PublicCommErr != nil {
		numan_log.Warn(ctx).Err(writeOut.PublicCommErr).Dep(numan_log.DepRedis).ConversationID(memberPayload.ConversationID).Msg("leave_conversation_public_comm_index_remove_failed")
	}
	if writeOut.EnqueueErr != nil {
		// Error already wrapped by ExecLeaveConversationWritePipeline; propagate it without wrapping again.
		return conversation_models.LeaveConversationOutput{}, writeOut.EnqueueErr
	}

	if isExtinction {
		if writeOut.ExtinctionRankErr != nil {
			numan_log.Warn(ctx).Err(writeOut.ExtinctionRankErr).Dep(numan_log.DepRedis).ConversationID(conversationPayload.ID).Lang(conversationPayload.Lang).Msg("community_extinction_recommendation_remove_failed")
		}
		if writeOut.ExtinctionPinDelErr != nil {
			numan_log.Warn(ctx).Err(writeOut.ExtinctionPinDelErr).Dep(numan_log.DepRedis).ConversationID(conversationPayload.ID).Lang(conversationPayload.Lang).Int("pin_slot", oldPinSlot).Msg("community_extinction_pin_cache_delete_failed")
		}
		if writeOut.ExtinctionPinCleanupErr != nil {
			numan_log.Warn(ctx).Err(writeOut.ExtinctionPinCleanupErr).Dep(numan_log.DepRedis).ConversationID(conversationPayload.ID).Lang(conversationPayload.Lang).Msg("community_extinction_pin_cleanup_failed")
		}
		if writeOut.ExtinctionConvObjectErr != nil {
			numan_log.Warn(ctx).Err(writeOut.ExtinctionConvObjectErr).Dep(numan_log.DepRedis).ConversationID(conversationPayload.ID).Msg("conversation_extinction_cache_update_failed")
		}
	}

	// ── ÉTAPE 4 : NOTIFICATION ET SYNCHRONISATION TEMPS RÉEL ────────────────
	go func(convID int64, convType int, mem member_models.MemberPayload, newOwnerID int64) {
		backgroundContext := numan_log.DetachContext(ctx)
		cache_service.InvalidateConvAvatarPreview(backgroundContext, convID)
		cache_service.BumpConvDomainRevision(backgroundContext, convID, cache_service.DomainRevConvMembers, nil)

		// Mode Twitch (Communautés) : 0 lecture Conv ; en communauté publique, O(1) Sync Ledger sur les membres affectés uniquement (sortant + éventuel nouveau propriétaire).
		if convType == variables.ConversationTypeCommunityPriv || convType == variables.ConversationTypeCommunityPub {
			if errBroadcast := realtime_service.BroadcastToConversationWithTypeAndParticipants(backgroundContext, convID, convType, "member.left", mem, nil); errBroadcast != nil {
				numan_log.Warn(backgroundContext).Err(errBroadcast).Dep(numan_log.DepWebSocket).ConversationID(convID).Msg("member_left_ws_broadcast_failed")
			}
			if convType == variables.ConversationTypeCommunityPub {
				var affected [2]int64
				affected[0] = mem.UserID
				affectedSlice := affected[:1]
				if newOwnerID > 0 && newOwnerID != mem.UserID {
					affected[1] = newOwnerID
					affectedSlice = affected[:2]
				}
				if errSync := cache_service.RecordConversationMutation(backgroundContext, convID, affectedSlice); errSync != nil {
					numan_log.Warn(backgroundContext).Err(errSync).Dep(numan_log.DepRedis).ConversationID(convID).Action(numan_log.ActionSync).Msg("leave_conversation_sync_ledger_record_failed")
				}
			} else if errSync := cache_service.RecordConversationMutationForConversation(backgroundContext, convID, mem.UserID); errSync != nil {
				numan_log.Warn(backgroundContext).Err(errSync).Dep(numan_log.DepRedis).ConversationID(convID).Action(numan_log.ActionSync).Msg("leave_conversation_sync_ledger_record_failed")
			}
			return
		}

		// Mode Fan-Out (MP / Groupes) : une seule lecture SMEMBERS réutilisée pour WS + Sync Ledger
		participantsStringList, errMembers := redis.ConvParticipants.SMembers(backgroundContext, convID)
		if errMembers != nil {
			numan_log.Warn(backgroundContext).Err(errMembers).Dep(numan_log.DepRedis).ConversationID(convID).Msg("leave_conversation_participants_read_failed")
		}
		participants := pkg.ParseInt64List(participantsStringList)

		if errBroadcast := realtime_service.BroadcastToConversationWithTypeAndParticipants(backgroundContext, convID, convType, "member.left", mem, participants); errBroadcast != nil {
			numan_log.Warn(backgroundContext).Err(errBroadcast).Dep(numan_log.DepWebSocket).ConversationID(convID).Msg("member_left_ws_broadcast_failed")
		}

		// On ajoute l'utilisateur qui vient de partir pour forcer son client à effacer la conv localement au prochain /sync
		syncTargetIDs := append(participants, mem.UserID)
		if errSync := cache_service.RecordConversationMutation(backgroundContext, convID, syncTargetIDs); errSync != nil {
			numan_log.Warn(backgroundContext).Err(errSync).Dep(numan_log.DepRedis).ConversationID(convID).Action(numan_log.ActionSync).Msg("leave_conversation_sync_ledger_record_failed")
		}
	}(input.ConversationID, conversationPayload.Type, memberPayload, input.NewOwnerID)

	// ── ÉTAPE 6 : MARQUAGE D'ACTIVITÉ (DIRTY FLAG) ──────────────────────────
	latestActivityTimestampMs := writeOut.InboxUpdateAt
	if writeOut.SpeedCacheErr != nil || latestActivityTimestampMs <= 0 {
		latestActivityTimestampMs = cache_service.TouchInboxActivity(ctx, callerID)
	}

	return conversation_models.LeaveConversationOutput{
		InboxUpdateAt: latestActivityTimestampMs,
	}, nil
}
