package conversation_service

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
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/media_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/message_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/notification_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/realtime_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/security_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// ############################################################################
// # SERVICE : AJOUT DE MEMBRES À UNE CONVERSATION
// ############################################################################

// AddMembersToConversation orchestre l'ajout direct de membres ou l'envoi d'invitations
// en appliquant les matrices de confidentialité et les autorisations de groupe.
func AddMembersToConversation(ctx context.Context, callerID int64, input conversation_models.AddMemberInput) (conversation_models.AddMemberOutput, error) {
	if callerID <= 0 {
		return conversation_models.AddMemberOutput{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'identifiant utilisateur est invalide.", nil)
	}
	if err := input.Validate(); err != nil {
		// Error already wrapped by input.Validate; propagate it without wrapping again.
		return conversation_models.AddMemberOutput{}, err
	}

	numan_log.Debug(ctx).
		ConversationID(input.ConversationID).
		Count(len(input.ParticipantIDs)).
		Action(numan_log.ActionUpdate).
		Msg("conversation_add_members_started")

	// ── ÉTAPE 1 : CONTRÔLE D'ACCÈS DU DEMANDEUR (CALLER) ────────────────────
	callerMember, errSecurity := security_service.LeftMember(ctx, input.ConversationID, callerID)
	if errSecurity != nil {
		// Error already wrapped by security_service.LeftMember; propagate it without wrapping again.
		return conversation_models.AddMemberOutput{}, errSecurity
	}
	if callerMember.Role < variables.MemberRoleNormal {
		return conversation_models.AddMemberOutput{}, numan_error.NewForbidden(numan_error.CodeForbidden, "Accès refusé : vous ne faites pas partie de cette conversation.", nil)
	}

	// ── ÉTAPE 2 : VÉRIFICATION DE LA CONVERSATION ────────────────────────────
	conversationPayload, errConv := object_cache_service.GetConversationFromObjectCache(ctx, input.ConversationID)
	if errConv != nil {
		if appErr, ok := numan_error.AsAppError(errConv); ok && appErr.HTTPStatus >= http.StatusInternalServerError {
			// Error already wrapped by object_cache_service.GetConversationFromObjectCache; propagate it without wrapping again.
			return conversation_models.AddMemberOutput{}, errConv
		}
		return conversation_models.AddMemberOutput{}, numan_error.NewNotFound(numan_error.CodeNotFound, "Conversation introuvable ou inactive.", nil)
	}
	if conversationPayload.State != variables.ConversationStateAll {
		return conversation_models.AddMemberOutput{}, numan_error.NewNotFound(numan_error.CodeNotFound, "Conversation introuvable ou inactive.", nil)
	}

	return addMembersToConversationLoaded(ctx, callerID, callerMember, conversationPayload, input)
}

func addMembersToConversationLoaded(
	ctx context.Context,
	callerID int64,
	callerMember member_models.MemberPayload,
	conversationPayload conversation_models.ConversationPayload,
	input conversation_models.AddMemberInput,
) (conversation_models.AddMemberOutput, error) {
	if conversationPayload.Type == variables.ConversationTypeDirect {
		return conversation_models.AddMemberOutput{}, numan_error.NewForbidden(numan_error.CodeForbidden, "Impossible d'ajouter des participants à un message privé individuel.", nil)
	}

	if !conversationPayload.Settings.AddMemberPermission && callerMember.Role == variables.MemberRoleNormal {
		return conversation_models.AddMemberOutput{}, numan_error.NewForbidden(numan_error.CodeForbidden, "Seuls les administrateurs peuvent ajouter des membres à ce groupe.", nil)
	}

	output := conversation_models.AddMemberOutput{
		AddedUserIDs:    make([]int64, 0),
		InvitedUserIDs:  make([]int64, 0),
		RejectedUserIDs: make([]int64, 0),
		MessageIDs:      make([]int64, 0),
		ConversationIDs: make([]int64, 0),
	}

	currentTime := domain.NowTime()
	nowMs := domain.TimeToMillis(currentTime)
	defaultSettings := member_models.DefaultMemberSettings(conversationPayload.Type)
	defaultSettingsLite := service.ToMemberSettingsLite(defaultSettings)

	// Pré-chargement batché L1 des profils quand plusieurs candidats sont fournis.
	var batchUsers map[int64]lite_models.UserLiteRequest
	if len(input.ParticipantIDs) > 1 {
		candidateIDs := make([]int64, 0, len(input.ParticipantIDs))
		for _, uid := range input.ParticipantIDs {
			if uid != callerID {
				candidateIDs = append(candidateIDs, uid)
			}
		}
		if len(candidateIDs) > 1 {
			if loadedUsers, errBatch := cache_service.GetUsersLiteBatch(ctx, candidateIDs); errBatch == nil {
				batchUsers = loadedUsers
			}
		}
	}

	type directAddEntry struct {
		payload    member_models.MemberPayload
		lite       lite_models.MemberLiteRequest
		targetLite lite_models.UserLiteRequest
	}
	directAdds := make([]directAddEntry, 0, len(input.ParticipantIDs))
	inviteTargets := make([]int64, 0)

	// ── ÉTAPE 3 : FILTRAGE ET VALIDATION DES CANDIDATS ──────────────────────
	for _, targetUserID := range input.ParticipantIDs {
		if targetUserID == callerID {
			continue // Exclusion de l'émetteur
		}

		// A. Empreinte de confidentialité via Speed Cache L1 (avec fallback L2/L3 si absent du batch)
		var targetUserLite lite_models.UserLiteRequest
		var errUserLite error
		if u, ok := batchUsers[targetUserID]; ok && u.ID != 0 {
			targetUserLite = u
		} else {
			targetUserLite, errUserLite = cache_service.GetUserLite(ctx, targetUserID)
		}
		if errUserLite != nil || targetUserLite.ID == 0 {
			output.RejectedUserIDs = append(output.RejectedUserIDs, targetUserID)
			continue
		}

		// B. Évaluation relationnelle (Target -> Caller)
		relationState := cache_service.RelationValue(ctx, callerID, targetUserID)
		if relationState == variables.RelationStateBlocked {
			// Blocage actif
			output.RejectedUserIDs = append(output.RejectedUserIDs, targetUserID)
			continue
		}

		// Contrôle de permission de contact
		canCommunicate := false
		switch targetUserLite.ConversationPermission {
		case 0:
			canCommunicate = true
		case 1:
			canCommunicate = relationState >= variables.RelationStateFollow // Abonné ou ami
		case 2:
			canCommunicate = relationState == variables.RelationStateFriend // Ami uniquement
		}

		if !canCommunicate {
			output.RejectedUserIDs = append(output.RejectedUserIDs, targetUserID)
			continue
		}

		// Contrôle de permission d'ajout direct
		canAddDirectly := false
		switch targetUserLite.AddGroupPermission {
		case 0:
			canAddDirectly = true
		case 1:
			canAddDirectly = relationState == variables.RelationStateFriend
		case 2:
			canAddDirectly = false
		}

		if canAddDirectly {
			memberPayload := member_models.MemberPayload{
				ID:                pkg.GenerateID(),
				ConversationID:    conversationPayload.ID,
				UserID:            targetUserID,
				Role:              variables.MemberRoleNormal,
				Settings:          defaultSettings,
				JoinedAt:          nowMs,
				FrozenMessageID:   0,
				LastReadMessageID: 0,
				UnreadCount:       0,
				CreatedAt:         nowMs,
				UpdatedAt:         nowMs,
			}

			if err := memberPayload.Validate(); err != nil {
				// Error already wrapped by memberPayload.Validate; propagate it without wrapping again.
				return conversation_models.AddMemberOutput{}, err
			}

			directAdds = append(directAdds, directAddEntry{
				payload: memberPayload,
				lite: lite_models.MemberLiteRequest{
					ConversationID:    conversationPayload.ID,
					UserID:            targetUserID,
					Role:              variables.MemberRoleNormal,
					Settings:          defaultSettingsLite,
					FrozenMessageID:   0,
					LastReadMessageID: 0,
					UnreadCount:       0,
					JoinedAt:          nowMs,
				},
				targetLite: targetUserLite,
			})
		} else {
			inviteTargets = append(inviteTargets, targetUserID)
		}
	}

	// ── ÉTAPE 3B : FLUSH BATCHÉ DES AJOUTS DIRECTS (1 RTT PAR TIER) ─────────
	if len(directAdds) > 0 {
		memberPayloads := make([]member_models.MemberPayload, len(directAdds))
		memberLites := make([]lite_models.MemberLiteRequest, len(directAdds))
		enqueueItems := make([]redis.EnqueueItem, len(directAdds))
		for i, entry := range directAdds {
			memberPayloads[i] = entry.payload
			memberLites[i] = entry.lite
			enqueueItems[i] = redis.EnqueueItem{
				ID:           entry.payload.ID,
				PartitionKey: conversationPayload.ID,
				Entity:       redis.EntityMembers,
				Action:       redis.ActionCreate,
				Data:         entry.payload,
				Target:       redis.TargetAll,
			}
		}

		if errSetMem := object_cache_service.SetMembersInObjectCache(ctx, memberPayloads...); errSetMem != nil {
			numan_log.Warn(ctx).Err(errSetMem).Dep(numan_log.DepRedis).ConversationID(conversationPayload.ID).Msg("conversation_member_add_object_cache_set_failed")
		}
		if errSpeed := cache_service.AddMembersToSpeedCacheForType(ctx, conversationPayload.ID, conversationPayload.Type, memberLites...); errSpeed != nil {
			numan_log.Warn(ctx).Err(errSpeed).Dep(numan_log.DepRedis).ConversationID(conversationPayload.ID).Msg("conversation_member_add_speed_cache_failed")
		}
		if errEnqueue := redis.EnqueueDBBatch(ctx, enqueueItems); errEnqueue != nil {
			numan_log.Error(ctx).
				Err(errEnqueue).
				Dep(numan_log.DepRedis).
				Entity(string(redis.EntityMembers), enqueueItems[0].ID).
				Action(numan_log.ActionCreate).
				ConversationID(conversationPayload.ID).
				Msg("conversation_member_add_enqueue_failed")
		}

		callerLite, errCallerLite := cache_service.GetUserLite(ctx, callerID)
		if errCallerLite != nil {
			numan_log.Warn(ctx).Err(errCallerLite).Dep(numan_log.DepRedis).ConversationID(conversationPayload.ID).Msg("conversation_member_add_caller_profile_load_failed")
		}

		for _, entry := range directAdds {
			targetUserID := entry.payload.UserID
			targetUserLite := entry.targetLite

			if conversationPayload.Type == variables.ConversationTypeCommunityPub {
				added, errIdx := cache_service.AddUserPublicCommunity(ctx, targetUserID, conversationPayload.ID)
				if errIdx != nil {
					numan_log.Warn(ctx).Err(errIdx).Dep(numan_log.DepRedis).ConversationID(conversationPayload.ID).TargetUserID(targetUserID).Msg("conversation_member_add_public_comm_index_failed")
				} else if added {
					if errGrowth := cache_service.RecordCommunityMemberJoin(ctx, conversationPayload.ID); errGrowth != nil {
						numan_log.Warn(ctx).Err(errGrowth).Dep(numan_log.DepRedis).ConversationID(conversationPayload.ID).Msg("conversation_member_add_community_growth_record_failed")
					}
				}
			}

			systemMessageInput := message_models.CreateMessageInput{
				MessageType: variables.MessageTypeSystem,
				Content:     "",
				Attachments: map[string]any{
					"sys_action": variables.SysActionMemberJoinedThanksTo,
					"actor": map[string]any{
						"id":       callerLite.ID,
						"username": callerLite.Username,
					},
					"target": map[string]any{
						"id":       targetUserLite.ID,
						"username": targetUserLite.Username,
					},
				},
			}
			// Expédition asynchrone du message de bienvenue système
			message_service.CreateSystemMessageAsync(ctx, callerID, input.ConversationID, systemMessageInput)

			output.AddedUserIDs = append(output.AddedUserIDs, targetUserID)

			// Diffusion temps réel asynchrone (réutilise targetUserLite déjà chargé)
			go func(payload member_models.MemberPayload, targetLite lite_models.UserLiteRequest, convID int64, targetID int64, convType int, initiatorID int64) {
				backgroundContext := numan_log.DetachContext(ctx)

				isUserOnline := false
				if targetLite.ShowOnlineStatus {
					isUserOnline = cache_service.IsUserOnline(backgroundContext, payload.UserID)
				}

				memberView := member_models.MemberView{
					MemberPayload: payload,
					Username:      targetLite.Username,
					IsOnline:      isUserOnline,
				}

				if convType == variables.ConversationTypeCommunityPriv || convType == variables.ConversationTypeCommunityPub {
					memberView.AvatarCommunityID = targetLite.ProfilePictureID
				} else if targetLite.ProfilePictureID > 0 {
					if avatarView, errMedia := media_service.GenerateMediaViewCascade(backgroundContext, targetLite.ProfilePictureID, payload.UserID, 0, initiatorID); errMedia == nil {
						memberView.Avatar = avatarView
					}
				}

				if errBroadcast := realtime_service.BroadcastToConversation(backgroundContext, convID, "member.added", memberView); errBroadcast != nil {
					numan_log.Warn(backgroundContext).Err(errBroadcast).Dep(numan_log.DepWebSocket).ConversationID(convID).TargetUserID(targetID).Msg("member_added_ws_broadcast_failed")
				}
				if errDist := realtime_service.DistributeToUsers(backgroundContext, variables.NotificationConversationCreated, conversationPayload, []int64{targetID}); errDist != nil {
					numan_log.Warn(backgroundContext).Err(errDist).Dep(numan_log.DepWebSocket).ConversationID(convID).TargetUserID(targetID).Msg("conversation_created_ws_distribute_failed")
				}

				// Signalement dans le registre de synchronisation
				participantsList, errMembers := redis.ConvParticipants.SMembers(backgroundContext, convID)
				if errMembers != nil {
					numan_log.Warn(backgroundContext).Err(errMembers).Dep(numan_log.DepRedis).ConversationID(convID).Msg("conversation_add_member_participants_read_failed")
				} else {
					participantIDs := pkg.ParseInt64List(participantsList)
					if errSync := cache_service.RecordConversationMutation(backgroundContext, convID, participantIDs); errSync != nil {
						numan_log.Warn(backgroundContext).Err(errSync).Dep(numan_log.DepRedis).ConversationID(convID).Action(numan_log.ActionSync).Msg("conversation_add_member_sync_ledger_record_failed")
					}
				}
			}(entry.payload, targetUserLite, conversationPayload.ID, targetUserID, conversationPayload.Type, callerID)
		}
	}

	// ── ÉTAPE 3C : ENVOI DES INVITATIONS (MESSAGE TYPE 6) ───────────────────
	for _, targetUserID := range inviteTargets {
		directConvID, errDirect := getOrCreateDirectConversation(ctx, callerID, targetUserID)
		if errDirect == nil {
			inviteAttachments := map[string]any{
				"conversation_id": conversationPayload.ID,
			}

			inviteMessageInput := message_models.CreateMessageInput{
				MessageType: variables.MessageTypeInvite,
				Content:     "",
				Attachments: inviteAttachments,
			}

			messageOutput, errCreateMsg := message_service.CreateMessage(ctx, callerID, directConvID, inviteMessageInput, true)
			if errCreateMsg == nil && messageOutput.MessageID > 0 {
				output.MessageIDs = append(output.MessageIDs, messageOutput.MessageID)
				output.ConversationIDs = append(output.ConversationIDs, directConvID)
				output.InvitedUserIDs = append(output.InvitedUserIDs, targetUserID)

				go func(invitedID int64, sourceConvID int64) {
					bgCtx := numan_log.DetachContext(ctx)
					if errNotif := notification_service.DispatchNotification(bgCtx, invitedID, callerID, variables.EventGroupInvited, sourceConvID); errNotif != nil {
						numan_log.Warn(bgCtx).Err(errNotif).ConversationID(sourceConvID).TargetUserID(invitedID).Msg("group_invite_notification_dispatch_failed")
					}
				}(targetUserID, conversationPayload.ID)
			}
		} else {
			output.RejectedUserIDs = append(output.RejectedUserIDs, targetUserID)
		}
	}

	// ── ÉTAPE 4 : HORODATAGE DE L'ACTIVITÉ (DIRTY FLAG) ─────────────────────
	latestActivityTimestampMs := cache_service.TouchInboxActivity(ctx, callerID)
	output.InboxUpdateAt = latestActivityTimestampMs

	return output, nil
}
