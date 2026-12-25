package conversation_service

import (
	"context"
	"net/http"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/conversation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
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

	// ── ÉTAPE 1 : CONTRÔLE D'ACCÈS ET RÉCUPÉRATION L1 ───────────────────────
	memberPayload, errSecurity := security_service.LeftMember(ctx, input.ConversationID, callerID)
	if errSecurity != nil {
		// Error already wrapped by security_service.LeftMember; propagate it without wrapping again.
		return conversation_models.LeaveConversationOutput{}, errSecurity
	}

	conversationPayload, errCache := object_cache_service.GetConversationFromObjectCache(ctx, input.ConversationID)
	if errCache != nil {
		if appErr, ok := numan_error.AsAppError(errCache); ok && appErr.HTTPStatus >= http.StatusInternalServerError {
			// Error already wrapped by object_cache_service.GetConversationFromObjectCache; propagate it without wrapping again.
			return conversation_models.LeaveConversationOutput{}, errCache
		}
		return conversation_models.LeaveConversationOutput{}, numan_error.NewNotFound(numan_error.CodeNotFound, "Impossible de charger les détails de la conversation.", nil)
	}
	if conversationPayload.ID == 0 {
		return conversation_models.LeaveConversationOutput{}, numan_error.NewNotFound(numan_error.CodeNotFound, "Impossible de charger les détails de la conversation.", nil)
	}

	// ── ÉTAPE 2 : GESTION DU PROPRIÉTAIRE (GROUPES & COMMUNAUTÉS) ───────────
	// Lecture O(1) du nombre de participants actifs dans la RAM
	activeParticipantCount, errCard := redis.ConvParticipants.SCard(ctx, input.ConversationID)
	if errCard != nil {
		numan_log.Warn(ctx).Err(errCard).Dep(numan_log.DepRedis).ConversationID(input.ConversationID).Msg("leave_conversation_participants_count_failed")
	}

	enqueueItems := make([]redis.EnqueueItem, 0, 3)

	if conversationPayload.Type > variables.ConversationTypeDirect && memberPayload.Role == variables.MemberRoleOwner && activeParticipantCount > 1 {
		if input.NewOwnerID == 0 {
			return conversation_models.LeaveConversationOutput{}, numan_error.NewForbidden(numan_error.CodeForbidden, "Vous devez impérativement transférer la propriété à un administrateur avant de quitter le groupe.", nil)
		}

		newOwnerPayload, errOwnerSecurity := security_service.LeftMember(ctx, input.ConversationID, input.NewOwnerID)
		if errOwnerSecurity != nil {
			if appErr, ok := numan_error.AsAppError(errOwnerSecurity); ok && appErr.HTTPStatus >= http.StatusInternalServerError {
				// Error already wrapped by security_service.LeftMember; propagate it without wrapping again.
				return conversation_models.LeaveConversationOutput{}, errOwnerSecurity
			}
			return conversation_models.LeaveConversationOutput{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Le nouveau propriétaire désigné doit être un administrateur actif du groupe.", nil)
		}
		if newOwnerPayload.Role != variables.MemberRoleAdmin {
			return conversation_models.LeaveConversationOutput{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Le nouveau propriétaire désigné doit être un administrateur actif du groupe.", nil)
		}

		// Promotion du successeur
		newOwnerPayload.Role = variables.MemberRoleOwner
		newOwnerPayload.UpdatedAt = domain.NowMillis()

		if errSetOwner := object_cache_service.SetMemberInObjectCache(ctx, newOwnerPayload); errSetOwner != nil {
			numan_log.Warn(ctx).Err(errSetOwner).Dep(numan_log.DepRedis).ConversationID(input.ConversationID).TargetUserID(newOwnerPayload.UserID).Msg("leave_conversation_new_owner_cache_update_failed")
		}
		enqueueItems = append(enqueueItems, redis.EnqueueItem{
			ID:           newOwnerPayload.ID,
			PartitionKey: input.ConversationID,
			Entity:       redis.EntityMembers,
			Action:       redis.ActionUpdate,
			Data:         newOwnerPayload,
			Target:       redis.TargetAll,
		})
	}

	// ── ÉTAPE 3 : APPLICATION DU DÉPART (SOFT DELETE) ───────────────────────
	memberPayload.Role = variables.MemberRoleLeft
	memberPayload.UpdatedAt = domain.NowMillis()

	if errSetMem := object_cache_service.SetMemberInObjectCache(ctx, memberPayload); errSetMem != nil {
		numan_log.Warn(ctx).Err(errSetMem).Dep(numan_log.DepRedis).ConversationID(input.ConversationID).Msg("leave_conversation_member_object_cache_update_failed")
	}
	latestActivityTimestampMs, errRemoveSpeed := cache_service.RemoveMemberFromSpeedCacheWithTimestampForType(ctx, memberPayload.ConversationID, memberPayload.UserID, conversationPayload.Type)
	if errRemoveSpeed != nil {
		numan_log.Warn(ctx).Err(errRemoveSpeed).Dep(numan_log.DepRedis).ConversationID(memberPayload.ConversationID).Msg("leave_conversation_member_speed_cache_remove_failed")
	}

	if conversationPayload.Type == variables.ConversationTypeCommunityPub {
		if errIdx := cache_service.RemoveUserPublicCommunity(ctx, memberPayload.UserID, memberPayload.ConversationID); errIdx != nil {
			numan_log.Warn(ctx).Err(errIdx).Dep(numan_log.DepRedis).ConversationID(memberPayload.ConversationID).Msg("leave_conversation_public_comm_index_remove_failed")
		}
	}

	enqueueItems = append(enqueueItems, redis.EnqueueItem{
		ID:           memberPayload.ID,
		PartitionKey: input.ConversationID,
		Entity:       redis.EntityMembers,
		Action:       redis.ActionUpdate,
		Data:         memberPayload,
		Target:       redis.TargetAll,
	})
	errQueueLeave := redis.EnqueueDBBatch(ctx, enqueueItems)
	if errQueueLeave != nil {
		// Error already wrapped by redis.EnqueueDBBatch; propagate it without wrapping again.
		return conversation_models.LeaveConversationOutput{}, errQueueLeave
	}

	// ── ÉTAPE 4 : NOTIFICATION ET SYNCHRONISATION TEMPS RÉEL ────────────────
	go func() {
		backgroundContext := numan_log.DetachContext(ctx)

		errBroadcast := realtime_service.BroadcastToConversation(backgroundContext, input.ConversationID, "member.left", memberPayload)
		if errBroadcast != nil {
			numan_log.Warn(backgroundContext).Err(errBroadcast).Dep(numan_log.DepWebSocket).ConversationID(input.ConversationID).Msg("member_left_ws_broadcast_failed")
		}

		// SYNC LEDGER : On avertit tous les autres participants qu'une mutation globale a eu lieu
		participantsStringList, errMembers := redis.ConvParticipants.SMembers(backgroundContext, input.ConversationID)
		if errMembers != nil {
			numan_log.Warn(backgroundContext).Err(errMembers).Dep(numan_log.DepRedis).ConversationID(input.ConversationID).Msg("leave_conversation_participants_read_failed")
		}
		syncTargetIDs := pkg.ParseInt64List(participantsStringList)
		// On ajoute l'utilisateur qui vient de partir pour forcer son client à effacer la conv localement au prochain /sync
		syncTargetIDs = append(syncTargetIDs, memberPayload.UserID)

		if errSync := cache_service.RecordConversationMutation(backgroundContext, input.ConversationID, syncTargetIDs); errSync != nil {
			numan_log.Warn(backgroundContext).Err(errSync).Dep(numan_log.DepRedis).ConversationID(input.ConversationID).Action(numan_log.ActionSync).Msg("leave_conversation_sync_ledger_record_failed")
		}
	}()

	// ── ÉTAPE 5 : EXTINCTION ALGORITHMIQUE DE LA CONVERSATION ───────────────
	// Si le partant était l'unique participant restant
	if activeParticipantCount <= 1 {
		if conversationPayload.Type == variables.ConversationTypeDirect {
			conversationPayload.State = variables.ConversationStatePrivateDelete
		} else {
			conversationPayload.State = variables.ConversationStateGroupDelete
		}
		if conversationPayload.Type == variables.ConversationTypeCommunityPub {
			oldPinSlot := conversationPayload.PinSlot
			conversationPayload.PinSlot = 0
			if conversationPayload.Lang != "" {
				if errRemRank := cache_service.RemoveRankedCommunity(ctx, conversationPayload.Lang, conversationPayload.ID); errRemRank != nil {
					numan_log.Warn(ctx).Err(errRemRank).Dep(numan_log.DepRedis).ConversationID(conversationPayload.ID).Lang(conversationPayload.Lang).Msg("community_extinction_recommendation_remove_failed")
				}
				if oldPinSlot > 0 {
					if errDelPin := cache_service.DeleteCommunityPinInCache(ctx, conversationPayload.Lang, oldPinSlot); errDelPin != nil {
						numan_log.Warn(ctx).Err(errDelPin).Dep(numan_log.DepRedis).ConversationID(conversationPayload.ID).Lang(conversationPayload.Lang).Int("pin_slot", oldPinSlot).Msg("community_extinction_pin_cache_delete_failed")
					}
				}
				if errRemPin := cache_service.RemoveCommunityPinByConversationID(ctx, conversationPayload.Lang, conversationPayload.ID); errRemPin != nil {
					numan_log.Warn(ctx).Err(errRemPin).Dep(numan_log.DepRedis).ConversationID(conversationPayload.ID).Lang(conversationPayload.Lang).Msg("community_extinction_pin_cleanup_failed")
				}
			}
		}
		conversationPayload.UpdatedAt = domain.NowMillis()

		if errSetConv := object_cache_service.SetConversationInObjectCache(ctx, conversationPayload); errSetConv != nil {
			numan_log.Warn(ctx).Err(errSetConv).Dep(numan_log.DepRedis).ConversationID(conversationPayload.ID).Msg("conversation_extinction_cache_update_failed")
		}
		if errQueueConv := redis.EnqueueDB(ctx, conversationPayload.ID, conversationPayload.ID, redis.EntityConversation, redis.ActionUpdate, conversationPayload, redis.TargetAll); errQueueConv != nil {
			numan_log.Error(ctx).Err(errQueueConv).Dep(numan_log.DepRedis).Entity(string(redis.EntityConversation), conversationPayload.ID).Action(numan_log.ActionUpdate).ConversationID(conversationPayload.ID).Msg("conversation_extinction_enqueue_failed")
		}
	}

	// ── ÉTAPE 6 : MARQUAGE D'ACTIVITÉ (DIRTY FLAG) ──────────────────────────
	if errRemoveSpeed != nil || latestActivityTimestampMs <= 0 {
		latestActivityTimestampMs = cache_service.TouchInboxActivity(ctx, callerID)
	}

	return conversation_models.LeaveConversationOutput{
		InboxUpdateAt: latestActivityTimestampMs,
	}, nil
}
