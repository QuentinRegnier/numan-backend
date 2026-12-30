package conversation_service

import (
	"context"
	"net/http"
	"strconv"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/compliance_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/conversation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/media_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/member_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/message_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/compliance_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/media_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/message_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/notification_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/realtime_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// ############################################################################
// # SERVICE : CRÉATION DE CONVERSATION (MP OU GROUPE)
// ############################################################################

type groupDirectAddEntry struct {
	payload    member_models.MemberPayload
	lite       lite_models.MemberLiteRequest
	targetLite lite_models.UserLiteRequest
}

// CreateConversation valide les règles d'intégrité, instancie la conversation
// et initialise ses participants en base et en cache.
func CreateConversation(ctx context.Context, callerID int64, input conversation_models.CreateConversationInput) (conversation_models.CreateConversationOutput, error) {
	if callerID <= 0 {
		return conversation_models.CreateConversationOutput{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'identifiant utilisateur est invalide.", nil)
	}
	if err := input.Validate(); err != nil {
		// Error already wrapped by input.Validate; propagate it without wrapping again.
		return conversation_models.CreateConversationOutput{}, err
	}

	// ── ÉTAPE 1 : VALIDATIONS MÉTIER PRÉLIMINAIRES ─────────────────────────
	if input.Type == variables.ConversationTypeCommunityPriv || input.Type == variables.ConversationTypeCommunityPub {
		return conversation_models.CreateConversationOutput{}, numan_error.NewForbidden(numan_error.CodeForbidden, "La création de communautés requiert le point d'entrée dédié.", nil)
	}

	if input.Type == variables.ConversationTypeDirect && len(input.ParticipantIDs) != 1 {
		return conversation_models.CreateConversationOutput{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Un message privé doit comporter exactement un participant cible.", nil)
	}

	cleanedTitle := ""
	if input.Type == variables.ConversationTypeGroup {
		cleanedTitle = pkg.CleanStr(input.Title)
		if cleanedTitle == "" {
			return conversation_models.CreateConversationOutput{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Un groupe requiert obligatoirement un titre valide.", nil)
		}
	}

	// ── ÉTAPE 2 : CONTRÔLE DE CONFIDENTIALITÉ DES MESSAGES PRIVÉS ──────────
	if input.Type == variables.ConversationTypeDirect {
		targetUserID := input.ParticipantIDs[0]
		if targetUserID == callerID {
			return conversation_models.CreateConversationOutput{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Création de conversation avec soi-même interdite.", nil)
		}

		// Lecture L1 pipelinée en 1 RTT CoreClient : UsersLite(target) + SpeedRelations(callerID -> target).
		l1 := redis.GetUsersLiteAndRelationsFromCallerL1(ctx, callerID, []int64{targetUserID})

		var targetUserLite lite_models.UserLiteRequest
		loadedUser := false
		if l1.UsersErr == nil && len(l1.UsersFound) == 1 && l1.UsersFound[0] {
			if redis.UnmarshalMsgPackString(l1.UsersRaw[0], &targetUserLite) == nil && targetUserLite.ID != 0 {
				loadedUser = true
			}
		}
		if !loadedUser {
			var errLite error
			targetUserLite, errLite = cache_service.GetUserLite(ctx, targetUserID)
			if errLite != nil {
				if appErr, ok := numan_error.AsAppError(errLite); ok && appErr.HTTPStatus >= http.StatusInternalServerError {
					// Error already wrapped by cache_service.GetUserLite; propagate it without wrapping again.
					return conversation_models.CreateConversationOutput{}, errLite
				}
				return conversation_models.CreateConversationOutput{}, numan_error.NewNotFound(numan_error.CodeNotFound, "Utilisateur cible introuvable.", nil)
			}
		}
		if targetUserLite.ID == 0 {
			return conversation_models.CreateConversationOutput{}, numan_error.NewNotFound(numan_error.CodeNotFound, "Utilisateur cible introuvable.", nil)
		}

		var relationState int
		loadedRel := false
		if l1.RelationsErr == nil && len(l1.RelationsFound) == 1 && l1.RelationsFound[0] {
			if parsed, errParse := strconv.Atoi(l1.RelationsRaw[0]); errParse == nil {
				relationState = parsed
				loadedRel = true
			}
		}
		if !loadedRel {
			relationState = cache_service.RelationValue(ctx, callerID, targetUserID)
		}

		if relationState == variables.RelationStateBlocked {
			return conversation_models.CreateConversationOutput{}, numan_error.NewForbidden(numan_error.CodeForbidden, "Action impossible : utilisateur bloqué.", nil)
		}

		canInitiateDirectMessage := false
		switch targetUserLite.ConversationPermission {
		case 0:
			canInitiateDirectMessage = true
		case 1:
			canInitiateDirectMessage = relationState >= variables.RelationStateFollow
		case 2:
			canInitiateDirectMessage = relationState == variables.RelationStateFriend
		}

		if !canInitiateDirectMessage {
			return conversation_models.CreateConversationOutput{}, numan_error.NewForbidden(numan_error.CodeForbidden, "Cet utilisateur refuse la réception de messages privés.", nil)
		}
	}

	// ── ÉTAPE 3 : INITIALISATION DE L'ENTITÉ CONVERSATION ───────────────────
	nowMs := domain.NowMillis()
	conversationID := pkg.GenerateID()

	conversationSettings := input.Settings
	if conversationSettings == (conversation_models.ConversationSettings{}) {
		conversationSettings = conversation_models.DefaultConversationSettings(input.Type)
	}

	conversationPayload := conversation_models.ConversationPayload{
		ID:           conversationID,
		Type:         input.Type,
		Title:        cleanedTitle,
		Description:  "",
		AvatarID:     0,
		State:        0,
		Settings:     conversationSettings,
		ExternalLink: models.ExternalLinks{},
		CreatedAt:    nowMs,
		UpdatedAt:    nowMs,
	}

	if err := conversationPayload.Validate(); err != nil {
		// Error already wrapped by conversationPayload.Validate; propagate it without wrapping again.
		return conversation_models.CreateConversationOutput{}, err
	}

	output := conversation_models.CreateConversationOutput{
		ConversationID: conversationID,
	}

	// ── ÉTAPE 4 : PEUPLEMENT ET EXPÉDITION DES PARTICIPANTS ─────────────────
	if input.Type == variables.ConversationTypeDirect {
		directMembers := []int64{callerID, input.ParticipantIDs[0]}
		defaultSettings := member_models.DefaultMemberSettings(conversationPayload.Type)
		defaultSettingsLite := service.ToMemberSettingsLite(defaultSettings)

		memberPayloads := make([]member_models.MemberPayload, len(directMembers))
		speedMembers := make([]lite_models.MemberLiteRequest, len(directMembers))
		enqueueItems := make([]redis.EnqueueItem, 0, 2+len(directMembers))
		enqueueItems = append(enqueueItems, redis.EnqueueItem{
			ID:           conversationID,
			PartitionKey: conversationID,
			Entity:       redis.EntityConversation,
			Action:       redis.ActionCreate,
			Data:         conversationPayload,
			Target:       redis.TargetAll,
		})

		for i, memberID := range directMembers {
			memberPayload := member_models.MemberPayload{
				ID:                pkg.GenerateID(),
				ConversationID:    conversationID,
				UserID:            memberID,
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
				return conversation_models.CreateConversationOutput{}, err
			}
			memberPayloads[i] = memberPayload
			speedMembers[i] = lite_models.MemberLiteRequest{
				ConversationID:    memberPayload.ConversationID,
				UserID:            memberPayload.UserID,
				Role:              memberPayload.Role,
				Settings:          defaultSettingsLite,
				FrozenMessageID:   0,
				LastReadMessageID: 0,
				UnreadCount:       0,
				JoinedAt:          nowMs,
			}
			enqueueItems = append(enqueueItems, redis.EnqueueItem{
				ID:           memberPayload.ID,
				PartitionKey: conversationID,
				Entity:       redis.EntityMembers,
				Action:       redis.ActionCreate,
				Data:         memberPayload,
				Target:       redis.TargetAll,
			})
		}

		lcenItem, lcenLabel, hasLCEN := compliance_service.BuildLCENEnqueueItem(ctx, callerID, 0, compliance_models.LCENActionCreate, compliance_models.LCENEntityConversation, conversationID)
		if hasLCEN {
			enqueueItems = append(enqueueItems, lcenItem)
		}

		if errSetObj := object_cache_service.SetConversationAndMembersInObjectCache(ctx, conversationPayload, memberPayloads...); errSetObj != nil {
			numan_log.Warn(ctx).Err(errSetObj).Dep(numan_log.DepRedis).ConversationID(conversationID).Msg("conversation_create_object_cache_set_failed")
		}
		if inboxTs, errSpeed := cache_service.IndexNewConversationInSpeedCache(ctx, conversationPayload, speedMembers, callerID); errSpeed != nil {
			numan_log.Warn(ctx).Err(errSpeed).Dep(numan_log.DepRedis).ConversationID(conversationID).Msg("direct_conversation_members_speed_cache_add_failed")
		} else if inboxTs > 0 {
			output.InboxUpdateAt = inboxTs
		}

		if errEnqueue := redis.EnqueueDBBatch(ctx, enqueueItems); errEnqueue != nil {
			// Error already wrapped by redis.EnqueueDBBatch; propagate it without wrapping again.
			return conversation_models.CreateConversationOutput{}, errEnqueue
		}
		if hasLCEN {
			compliance_service.RecordLCENMetric(lcenLabel)
		}

		if errDist := realtime_service.DistributeToUsers(ctx, variables.NotificationConversationCreated, conversationPayload, directMembers); errDist != nil {
			numan_log.Warn(ctx).Err(errDist).Dep(numan_log.DepWebSocket).ConversationID(conversationID).Msg("direct_conversation_created_ws_distribute_failed")
		}

	} else if input.Type == variables.ConversationTypeGroup {
		defaultSettings := member_models.DefaultMemberSettings(conversationPayload.Type)
		defaultSettingsLite := service.ToMemberSettingsLite(defaultSettings)

		ownerPayload := member_models.MemberPayload{
			ID:                pkg.GenerateID(),
			ConversationID:    conversationID,
			UserID:            callerID,
			Role:              variables.MemberRoleOwner,
			Settings:          defaultSettings,
			JoinedAt:          nowMs,
			FrozenMessageID:   0,
			LastReadMessageID: 0,
			UnreadCount:       0,
			CreatedAt:         nowMs,
			UpdatedAt:         nowMs,
		}

		if err := ownerPayload.Validate(); err != nil {
			// Error already wrapped by ownerPayload.Validate; propagate it without wrapping again.
			return conversation_models.CreateConversationOutput{}, err
		}

		// ── ÉTAPE 4A : RÉSOLUTION BATCHÉE DES PARTICIPANTS INITIAUX AVANT FLUSH ─
		// Charge UsersLite(caller + candidats) et SpeedRelations(callerID -> candidats) en 1 seul RTT CoreClient.
		queryIDs := make([]int64, 1, 1+len(input.ParticipantIDs))
		queryIDs[0] = callerID
		for _, uid := range input.ParticipantIDs {
			if uid != callerID {
				queryIDs = append(queryIDs, uid)
			}
		}

		var (
			callerLite    lite_models.UserLiteRequest
			hasCallerLite bool
			directAdds    []groupDirectAddEntry
			inviteTargets []int64
		)

		numCandidates := len(queryIDs) - 1
		if numCandidates > 0 {
			l1 := redis.GetUsersLiteAndRelationsFromCallerL1(ctx, callerID, queryIDs)

			if l1.UsersErr == nil && len(l1.UsersFound) > 0 && l1.UsersFound[0] {
				if redis.UnmarshalMsgPackString(l1.UsersRaw[0], &callerLite) == nil && callerLite.ID != 0 {
					hasCallerLite = true
				}
			}

			type resolvedCandidate struct {
				userID    int64
				userLite  lite_models.UserLiteRequest
				validUser bool
				relState  int
				hasRel    bool
			}
			candidates := make([]resolvedCandidate, numCandidates)
			var missedRelIndices []int
			var missedRelIDs []int64

			for i := 0; i < numCandidates; i++ {
				idx := i + 1
				targetUserID := queryIDs[idx]
				candidates[i].userID = targetUserID

				var targetUserLite lite_models.UserLiteRequest
				loadedUser := false
				if l1.UsersErr == nil && idx < len(l1.UsersFound) && l1.UsersFound[idx] {
					if redis.UnmarshalMsgPackString(l1.UsersRaw[idx], &targetUserLite) == nil && targetUserLite.ID != 0 {
						loadedUser = true
					}
				}
				if !loadedUser {
					if u, errLite := cache_service.GetUserLite(ctx, targetUserID); errLite == nil && u.ID != 0 {
						targetUserLite = u
						loadedUser = true
					}
				}
				if !loadedUser || targetUserLite.ID == 0 {
					continue
				}

				candidates[i].userLite = targetUserLite
				candidates[i].validUser = true

				if l1.RelationsErr == nil && idx < len(l1.RelationsFound) && l1.RelationsFound[idx] {
					if parsed, errParse := strconv.Atoi(l1.RelationsRaw[idx]); errParse == nil {
						candidates[i].relState = parsed
						candidates[i].hasRel = true
						continue
					}
				}
				missedRelIndices = append(missedRelIndices, i)
				missedRelIDs = append(missedRelIDs, targetUserID)
			}

			// Fallback batché L2 ($in) -> L3 (ANY($2)) -> L1 (1 HSET) + L2 (1 EnqueueDBBatch) sur les miss relationnels.
			if len(missedRelIDs) > 0 {
				resolvedRels := cache_service.ResolveMissedRelationsFromCallerBatch(ctx, callerID, missedRelIDs)
				for _, ci := range missedRelIndices {
					candidates[ci].relState = resolvedRels[candidates[ci].userID]
					candidates[ci].hasRel = true
				}
			}

			directAdds = make([]groupDirectAddEntry, 0, numCandidates)
			for i := range candidates {
				cand := &candidates[i]
				if !cand.validUser {
					output.RejectedUserIDs = append(output.RejectedUserIDs, cand.userID)
					continue
				}

				relationState := cand.relState
				if relationState == variables.RelationStateBlocked {
					output.RejectedUserIDs = append(output.RejectedUserIDs, cand.userID)
					continue
				}

				canCommunicate := false
				switch cand.userLite.ConversationPermission {
				case 0:
					canCommunicate = true
				case 1:
					canCommunicate = relationState >= variables.RelationStateFollow
				case 2:
					canCommunicate = relationState == variables.RelationStateFriend
				}
				if !canCommunicate {
					output.RejectedUserIDs = append(output.RejectedUserIDs, cand.userID)
					continue
				}

				canAddDirectly := false
				switch cand.userLite.AddGroupPermission {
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
						ConversationID:    conversationID,
						UserID:            cand.userID,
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
						return conversation_models.CreateConversationOutput{}, err
					}
					directAdds = append(directAdds, groupDirectAddEntry{
						payload: memberPayload,
						lite: lite_models.MemberLiteRequest{
							ConversationID:    conversationID,
							UserID:            cand.userID,
							Role:              variables.MemberRoleNormal,
							Settings:          defaultSettingsLite,
							FrozenMessageID:   0,
							LastReadMessageID: 0,
							UnreadCount:       0,
							JoinedAt:          nowMs,
						},
						targetLite: cand.userLite,
					})
				} else {
					inviteTargets = append(inviteTargets, cand.userID)
				}
			}
		}

		// ── ÉTAPE 4B : FLUSH UNIFIÉ (1 RTT PAR TIER : CONV + OWNER + DIRECT ADDS + LCEN) ─
		totalMembers := 1 + len(directAdds)
		allMemberPayloads := make([]member_models.MemberPayload, totalMembers)
		allMemberLites := make([]lite_models.MemberLiteRequest, totalMembers)
		allParticipantIDs := make([]int64, totalMembers)
		enqueueItems := make([]redis.EnqueueItem, 0, totalMembers+2)

		allMemberPayloads[0] = ownerPayload
		allMemberLites[0] = lite_models.MemberLiteRequest{
			ConversationID:    ownerPayload.ConversationID,
			UserID:            ownerPayload.UserID,
			Role:              ownerPayload.Role,
			Settings:          defaultSettingsLite,
			FrozenMessageID:   0,
			LastReadMessageID: 0,
			UnreadCount:       0,
			JoinedAt:          nowMs,
		}
		allParticipantIDs[0] = callerID

		enqueueItems = append(enqueueItems,
			redis.EnqueueItem{
				ID:           conversationID,
				PartitionKey: conversationID,
				Entity:       redis.EntityConversation,
				Action:       redis.ActionCreate,
				Data:         conversationPayload,
				Target:       redis.TargetAll,
			},
			redis.EnqueueItem{
				ID:           ownerPayload.ID,
				PartitionKey: conversationID,
				Entity:       redis.EntityMembers,
				Action:       redis.ActionCreate,
				Data:         ownerPayload,
				Target:       redis.TargetAll,
			},
		)

		for i, entry := range directAdds {
			allMemberPayloads[i+1] = entry.payload
			allMemberLites[i+1] = entry.lite
			allParticipantIDs[i+1] = entry.payload.UserID
			enqueueItems = append(enqueueItems, redis.EnqueueItem{
				ID:           entry.payload.ID,
				PartitionKey: conversationID,
				Entity:       redis.EntityMembers,
				Action:       redis.ActionCreate,
				Data:         entry.payload,
				Target:       redis.TargetAll,
			})
		}

		lcenItem, lcenLabel, hasLCEN := compliance_service.BuildLCENEnqueueItem(ctx, callerID, 0, compliance_models.LCENActionCreate, compliance_models.LCENEntityConversation, conversationID)
		if hasLCEN {
			enqueueItems = append(enqueueItems, lcenItem)
		}

		// 1 RTT ObjectClient : Conversation + Owner + DirectAdds
		if errSetObj := object_cache_service.SetConversationAndMembersInObjectCache(ctx, conversationPayload, allMemberPayloads...); errSetObj != nil {
			numan_log.Warn(ctx).Err(errSetObj).Dep(numan_log.DepRedis).ConversationID(conversationID).Msg("group_create_object_cache_set_failed")
		}

		// 1 RTT CoreClient : ConvMeta + ConvParticipants + ConvMembers + InboxActivity
		if inboxTs, errSpeed := cache_service.IndexNewConversationInSpeedCache(ctx, conversationPayload, allMemberLites, callerID); errSpeed != nil {
			numan_log.Warn(ctx).Err(errSpeed).Dep(numan_log.DepRedis).ConversationID(conversationID).Msg("group_speed_cache_index_failed")
		} else if inboxTs > 0 {
			output.InboxUpdateAt = inboxTs
		}

		// 1 RTT CoreClient : Write-Behind batch (Conv + Owner + DirectAdds + LCEN)
		if errEnqueue := redis.EnqueueDBBatch(ctx, enqueueItems); errEnqueue != nil {
			// Error already wrapped by redis.EnqueueDBBatch; propagate it without wrapping again.
			return conversation_models.CreateConversationOutput{}, errEnqueue
		}
		if hasLCEN {
			compliance_service.RecordLCENMetric(lcenLabel)
		}

		// 1 RTT PubSubClient : conversation.created pour le créateur + tous les membres ajoutés directement
		if errDist := realtime_service.DistributeToUsers(ctx, variables.NotificationConversationCreated, conversationPayload, allParticipantIDs); errDist != nil {
			numan_log.Warn(ctx).Err(errDist).Dep(numan_log.DepWebSocket).ConversationID(conversationID).Msg("group_conversation_created_ws_distribute_failed")
		}

		// ── ÉTAPE 4C : EFFETS DE BORD POST-CRÉATION BATCHÉS (DIRECT ADDS) ───────
		if len(directAdds) > 0 {
			output.AddedUserIDs = allParticipantIDs[1:totalMembers:totalMembers]

			if !hasCallerLite {
				var errCallerLite error
				callerLite, errCallerLite = cache_service.GetUserLite(ctx, callerID)
				if errCallerLite != nil {
					numan_log.Warn(ctx).Err(errCallerLite).Dep(numan_log.DepRedis).ConversationID(conversationID).Msg("conversation_member_add_caller_profile_load_failed")
				}
			}

			actorMap := map[string]any{
				"id":       callerLite.ID,
				"username": callerLite.Username,
			}
			sysMsgInputs := make([]message_models.CreateMessageInput, len(directAdds))
			for i, entry := range directAdds {
				sysMsgInputs[i] = message_models.CreateMessageInput{
					MessageType: variables.MessageTypeSystem,
					Content:     "",
					Attachments: map[string]any{
						"sys_action": variables.SysActionMemberJoinedThanksTo,
						"actor":      actorMap,
						"target": map[string]any{
							"id":       entry.targetLite.ID,
							"username": entry.targetLite.Username,
						},
					},
				}
			}

			callerIdentity := cache_service.UserIdentity{
				ID:               callerLite.ID,
				Username:         callerLite.Username,
				ProfilePictureID: callerLite.ProfilePictureID,
			}

			// 1. Messages système batchés (1 seul fan-out SpeedCache + 1 seul EnqueueDBBatch)
			message_service.CreateSystemMessagesBatchAsync(
				ctx,
				callerID,
				conversationID,
				sysMsgInputs,
				ownerPayload,
				&conversationPayload,
				&callerIdentity,
			)

			// 2. 1 seule goroutine batchée : présence + avatars + member.added + 1 seul RecordConversationMutation
			bgCtx := numan_log.DetachContext(ctx)
			go func(
				entries []groupDirectAddEntry,
				conv conversation_models.ConversationPayload,
				participants []int64,
				initiatorID int64,
			) {
				// A. Présence en lot uniquement pour les cibles affichant leur statut en ligne
				var onlineQueryIDs []int64
				var onlineEntryIndices []int
				for i := range entries {
					if entries[i].targetLite.ShowOnlineStatus {
						onlineQueryIDs = append(onlineQueryIDs, entries[i].payload.UserID)
						onlineEntryIndices = append(onlineEntryIndices, i)
					}
				}
				var onlineFlags []bool
				if len(onlineQueryIDs) > 0 {
					onlineFlags = make([]bool, len(entries))
					res := cache_service.AreUsersOnlineSlice(bgCtx, onlineQueryIDs)
					for j, entryIdx := range onlineEntryIndices {
						if j < len(res) {
							onlineFlags[entryIdx] = res[j]
						}
					}
				}

				// B. Résolution batchée des avatars en 1 RTT (au lieu de N cascades)
				var avatarReqs []media_service.AvatarMediaRequest
				var avatarEntryIndices []int
				for i := range entries {
					if entries[i].targetLite.ProfilePictureID > 0 {
						avatarReqs = append(avatarReqs, media_service.AvatarMediaRequest{
							MediaID:  entries[i].targetLite.ProfilePictureID,
							AuthorID: entries[i].payload.UserID,
						})
						avatarEntryIndices = append(avatarEntryIndices, i)
					}
				}
				var avatarViews []media_models.MediaView
				if len(avatarReqs) > 0 {
					avatarViews = make([]media_models.MediaView, len(entries))
					views, errs := media_service.GenerateAvatarViewsBatch(bgCtx, avatarReqs, initiatorID)
					for j, entryIdx := range avatarEntryIndices {
						if j < len(errs) && errs[j] == nil {
							avatarViews[entryIdx] = views[j]
						}
					}
				}

				// C. Broadcast member.added avec type et participants préchargés (0 GetConv, 0 SMembers)
				for i := range entries {
					var isOnline bool
					if onlineFlags != nil {
						isOnline = onlineFlags[i]
					}
					var avatar media_models.MediaView
					if avatarViews != nil {
						avatar = avatarViews[i]
					}
					memberView := member_models.MemberView{
						MemberPayload: entries[i].payload,
						Username:      entries[i].targetLite.Username,
						IsOnline:      isOnline,
						Avatar:        avatar,
					}
					if errBroadcast := realtime_service.BroadcastToConversationWithTypeAndParticipants(
						bgCtx,
						conv.ID,
						conv.Type,
						"member.added",
						memberView,
						participants,
					); errBroadcast != nil {
						numan_log.Warn(bgCtx).Err(errBroadcast).Dep(numan_log.DepWebSocket).ConversationID(conv.ID).TargetUserID(entries[i].payload.UserID).Msg("member_added_ws_broadcast_failed")
					}
				}

				// D. Enregistrement unique dans le registre de synchronisation (0 SMembers, 1 ZAddMultiple)
				if errSync := cache_service.RecordConversationMutation(bgCtx, conv.ID, participants); errSync != nil {
					numan_log.Warn(bgCtx).Err(errSync).Dep(numan_log.DepRedis).ConversationID(conv.ID).Action(numan_log.ActionSync).Msg("conversation_add_member_sync_ledger_record_failed")
				}
			}(directAdds, conversationPayload, allParticipantIDs, callerID)
		}

		// ── ÉTAPE 4D : ENVOI DES INVITATIONS (MESSAGE TYPE 6) ───────────────────
		for _, targetUserID := range inviteTargets {
			directConvID, errDirect := getOrCreateDirectConversation(ctx, callerID, targetUserID)
			if errDirect == nil {
				inviteMessageInput := message_models.CreateMessageInput{
					MessageType: variables.MessageTypeInvite,
					Content:     "",
					Attachments: map[string]any{
						"conversation_id": conversationPayload.ID,
					},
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
	}

	// ── ÉTAPE 5 : TOUCH ACTIVITÉ FINALE (UNIQUEMENT SI SPEED CACHE PIPELINE A ÉCHOUÉ) ─
	if output.InboxUpdateAt <= 0 {
		output.InboxUpdateAt = cache_service.TouchInboxActivity(ctx, callerID)
	}

	return output, nil
}
