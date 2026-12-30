package conversation_service

import (
	"context"
	"net/http"
	"strconv"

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

	// ── ÉTAPE 1 & 2 : PIPELINE L1 MEMBRE + CONVERSATION (1 RTT) & FALLBACKS ─
	callerMember, memberOK, conversationPayload, convOK := object_cache_service.GetMemberAndConversationL1(ctx, input.ConversationID, callerID)
	if !memberOK {
		var errSecurity error
		callerMember, errSecurity = security_service.LeftMemberRoleCheckSkipL1(ctx, input.ConversationID, callerID)
		if errSecurity != nil {
			// Error already wrapped by security_service.LeftMemberRoleCheckSkipL1; propagate it without wrapping again.
			return conversation_models.AddMemberOutput{}, errSecurity
		}
	} else if callerMember.Role < variables.MemberRoleNormal {
		return conversation_models.AddMemberOutput{}, numan_error.NewForbidden(numan_error.CodeForbidden, "Accès refusé : vous ne faites pas partie de cette conversation.", nil)
	}

	if !convOK {
		var errConv error
		conversationPayload, errConv = object_cache_service.GetConversationFromObjectCache(ctx, input.ConversationID)
		if errConv != nil {
			if appErr, ok := numan_error.AsAppError(errConv); ok && appErr.HTTPStatus >= http.StatusInternalServerError {
				// Error already wrapped by object_cache_service.GetConversationFromObjectCache; propagate it without wrapping again.
				return conversation_models.AddMemberOutput{}, errConv
			}
			return conversation_models.AddMemberOutput{}, numan_error.NewNotFound(numan_error.CodeNotFound, "Conversation introuvable ou inactive.", nil)
		}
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

	// Extraction des candidats distincts de l'appelant (stack array pour le cas courant 1 cible).
	var singleCandidate [1]int64
	var candidateIDs []int64
	if len(input.ParticipantIDs) == 1 {
		if input.ParticipantIDs[0] != callerID {
			singleCandidate[0] = input.ParticipantIDs[0]
			candidateIDs = singleCandidate[:]
		}
	} else {
		candidateIDs = make([]int64, 0, len(input.ParticipantIDs))
		for _, uid := range input.ParticipantIDs {
			if uid != callerID {
				candidateIDs = append(candidateIDs, uid)
			}
		}
	}

	// Pré-chargement L1 pipeliné en 1 RTT CoreClient : UsersLite MGET + SpeedRelations HMGET.
	var singleUser [1]lite_models.UserLiteRequest
	var singleUserOK [1]bool
	var singleRel [1]int
	var singleRelOK [1]bool
	var resolvedUsers []lite_models.UserLiteRequest
	var userOK []bool
	var resolvedRels []int
	var relOK []bool

	if len(candidateIDs) > 0 {
		nCand := len(candidateIDs)
		if nCand == 1 {
			resolvedUsers = singleUser[:]
			userOK = singleUserOK[:]
			resolvedRels = singleRel[:]
			relOK = singleRelOK[:]
		} else {
			resolvedUsers = make([]lite_models.UserLiteRequest, nCand)
			userOK = make([]bool, nCand)
			resolvedRels = make([]int, nCand)
			relOK = make([]bool, nCand)
		}

		l1Res := redis.GetUsersLiteAndRelationsFromCallerL1(ctx, callerID, candidateIDs)

		var missedUserIndices []int
		var missedUserIDs []int64
		if l1Res.UsersErr == nil && len(l1Res.UsersFound) == nCand {
			for i := range candidateIDs {
				if l1Res.UsersFound[i] {
					if errUn := redis.UnmarshalMsgPackString(l1Res.UsersRaw[i], &resolvedUsers[i]); errUn == nil && resolvedUsers[i].ID != 0 {
						userOK[i] = true
						continue
					}
				}
				missedUserIndices = append(missedUserIndices, i)
				missedUserIDs = append(missedUserIDs, candidateIDs[i])
			}
		} else {
			missedUserIndices = make([]int, nCand)
			missedUserIDs = candidateIDs
			for i := range candidateIDs {
				missedUserIndices[i] = i
			}
		}

		// Fallback L2/L3 uniquement pour les UsersLite manquants en L1.
		if len(missedUserIDs) == 1 {
			if u, errU := cache_service.GetUserLite(ctx, missedUserIDs[0]); errU == nil && u.ID != 0 {
				resolvedUsers[missedUserIndices[0]] = u
				userOK[missedUserIndices[0]] = true
			}
		} else if len(missedUserIDs) > 1 {
			loadedUsers, errBatch := cache_service.GetUsersLiteBatch(ctx, missedUserIDs)
			if errBatch == nil {
				for _, idx := range missedUserIndices {
					if u, ok := loadedUsers[candidateIDs[idx]]; ok && u.ID != 0 {
						resolvedUsers[idx] = u
						userOK[idx] = true
					}
				}
			} else {
				for _, idx := range missedUserIndices {
					if u, errU := cache_service.GetUserLite(ctx, candidateIDs[idx]); errU == nil && u.ID != 0 {
						resolvedUsers[idx] = u
						userOK[idx] = true
					}
				}
			}
		}

		// Décodage L1 des relations + fallback L2/L3 uniquement pour les candidats existants.
		var missedRelIndices []int
		var missedRelIDs []int64
		hasL1Rels := l1Res.RelationsErr == nil && len(l1Res.RelationsFound) == nCand
		for i := range candidateIDs {
			if !userOK[i] {
				continue
			}
			if hasL1Rels && l1Res.RelationsFound[i] {
				if st, errParse := strconv.Atoi(l1Res.RelationsRaw[i]); errParse == nil {
					resolvedRels[i] = st
					relOK[i] = true
					continue
				}
			}
			missedRelIndices = append(missedRelIndices, i)
			missedRelIDs = append(missedRelIDs, candidateIDs[i])
		}

		if len(missedRelIDs) == 1 {
			resolvedRels[missedRelIndices[0]] = cache_service.RelationValue(ctx, callerID, missedRelIDs[0])
			relOK[missedRelIndices[0]] = true
		} else if len(missedRelIDs) > 1 {
			resolvedMap := cache_service.ResolveMissedRelationsFromCallerBatch(ctx, callerID, missedRelIDs)
			for _, idx := range missedRelIndices {
				resolvedRels[idx] = resolvedMap[candidateIDs[idx]]
				relOK[idx] = true
			}
		}
	}

	type directAddEntry struct {
		payload    member_models.MemberPayload
		lite       lite_models.MemberLiteRequest
		targetLite lite_models.UserLiteRequest
	}
	directAdds := make([]directAddEntry, 0, len(candidateIDs))
	var inviteTargets []int64

	// ── ÉTAPE 3 : FILTRAGE ET VALIDATION DES CANDIDATS ──────────────────────
	for i, targetUserID := range candidateIDs {
		if !userOK[i] || resolvedUsers[i].ID == 0 {
			output.RejectedUserIDs = append(output.RejectedUserIDs, targetUserID)
			continue
		}
		targetUserLite := resolvedUsers[i]

		// B. Évaluation relationnelle (Target -> Caller)
		relationState := resolvedRels[i]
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

	// ── ÉTAPE 3B : COMMIT SYNCHRONE PIPELINÉ EN 1 RTT CORECLIENT ────────────
	touchInCommit := len(directAdds) > 0 && len(inviteTargets) == 0
	var commitActivityErr error

	if len(directAdds) > 0 {
		var singleCommitEntry [1]redis.AddMemberCommitEntry
		var commitEntries []redis.AddMemberCommitEntry
		if len(directAdds) == 1 {
			singleCommitEntry[0] = redis.AddMemberCommitEntry{
				MemberID:      directAdds[0].payload.ID,
				UserID:        directAdds[0].payload.UserID,
				MemberPayload: directAdds[0].payload,
				MemberLite:    directAdds[0].lite,
			}
			commitEntries = singleCommitEntry[:]
		} else {
			commitEntries = make([]redis.AddMemberCommitEntry, len(directAdds))
			for i, entry := range directAdds {
				commitEntries[i] = redis.AddMemberCommitEntry{
					MemberID:      entry.payload.ID,
					UserID:        entry.payload.UserID,
					MemberPayload: entry.payload,
					MemberLite:    entry.lite,
				}
			}
		}

		isPublicComm := conversationPayload.Type == variables.ConversationTypeCommunityPub
		growthBucket := ""
		if isPublicComm {
			growthBucket = cache_service.CommunityRecoDateBucket(currentTime)
		}

		commitRes := redis.ExecAddMembersCommitPipeline(ctx, redis.AddMembersCommitParams{
			ConversationID:      conversationPayload.ID,
			CallerID:            callerID,
			NowMs:               nowMs,
			TouchCallerActivity: touchInCommit,
			IsPublicCommunity:   isPublicComm,
			GrowthDateBucket:    growthBucket,
			GrowthTTL:           variables.CommunityRecoTelemetryTTL,
			Entries:             commitEntries,
		})
		commitActivityErr = commitRes.ActivityErr

		if commitRes.ObjectCacheErr != nil {
			numan_log.Warn(ctx).Err(commitRes.ObjectCacheErr).Dep(numan_log.DepRedis).ConversationID(conversationPayload.ID).Msg("conversation_member_add_object_cache_set_failed")
		}
		if commitRes.SpeedCacheErr != nil {
			numan_log.Warn(ctx).Err(commitRes.SpeedCacheErr).Dep(numan_log.DepRedis).ConversationID(conversationPayload.ID).Msg("conversation_member_add_speed_cache_failed")
		}
		if commitRes.EnqueueErr != nil {
			numan_log.Error(ctx).
				Err(commitRes.EnqueueErr).
				Dep(numan_log.DepRedis).
				Entity(string(redis.EntityMembers), directAdds[0].payload.ID).
				Action(numan_log.ActionCreate).
				ConversationID(conversationPayload.ID).
				Msg("conversation_member_add_enqueue_failed")
		}
		if commitRes.SpeedCommunityErr != nil {
			numan_log.Warn(ctx).Err(commitRes.SpeedCommunityErr).Dep(numan_log.DepRedis).ConversationID(conversationPayload.ID).Msg("speed_community_l1_read_failed")
		}
		if isPublicComm && commitRes.SpeedCommunityFound {
			var commLite lite_models.CommunityLiteRequest
			if errDec := redis.UnmarshalMsgPackString(commitRes.SpeedCommunityRaw, &commLite); errDec == nil && commLite.ID != 0 {
				commLite.MemberCount += len(directAdds)
				if commLite.MemberCount < 0 {
					commLite.MemberCount = 0
				}
				if errSet := redis.SpeedCommunity.SetObject(ctx, commLite.ID, commLite); errSet != nil {
					numan_log.Warn(ctx).Err(errSet).Dep(numan_log.DepRedis).ConversationID(conversationPayload.ID).Msg("speed_community_member_count_update_failed")
				}
			}
		}
		if commitRes.PublicCommIndexErr != nil {
			numan_log.Warn(ctx).Err(commitRes.PublicCommIndexErr).Dep(numan_log.DepRedis).ConversationID(conversationPayload.ID).TargetUserID(directAdds[0].payload.UserID).Msg("conversation_member_add_public_comm_index_failed")
		}
		if commitRes.GrowthErr != nil {
			numan_log.Warn(ctx).Err(commitRes.GrowthErr).Dep(numan_log.DepRedis).ConversationID(conversationPayload.ID).Msg("conversation_member_add_community_growth_record_failed")
		}
		if touchInCommit && commitActivityErr != nil {
			numan_log.Warn(ctx).Err(commitActivityErr).Dep(numan_log.DepRedis).TargetUserID(callerID).Msg("inbox_activity_timestamp_update_failed")
		}

		output.AddedUserIDs = make([]int64, len(directAdds))
		for i, entry := range directAdds {
			output.AddedUserIDs[i] = entry.payload.UserID
		}

		// Traitement arrière-plan unifié par lot : identité appelant (sans UserSettings),
		// messages système préchargés en lot, diffusions WS et mutation du sync ledger côté serveur.
		go func(
			entries []directAddEntry,
			initiatorID int64,
			initiatorMember member_models.MemberPayload,
			conv conversation_models.ConversationPayload,
		) {
			bgCtx := numan_log.DetachContext(ctx)

			var callerIdent cache_service.UserIdentity
			idents, flags := cache_service.GetUsersIdentitySlice(bgCtx, []int64{initiatorID})
			if len(flags) == 1 && flags[0] {
				callerIdent = idents[0]
			} else {
				numan_log.Warn(bgCtx).Dep(numan_log.DepRedis).ConversationID(conv.ID).Msg("conversation_member_add_caller_profile_load_failed")
			}

			// NL-11 : Agrégation des événements système lors d'un ajout simultané de plusieurs membres.
			//   - 1 seul membre ajouté  -> événement individuel SysActionMemberJoinedThanksTo (conservé).
			//   - >1 membres ajoutés    -> 1 seul événement agrégé `members_added_batch` portant l'auteur,
			//                              tous les membres ajoutés (id + username), la date et la nature de l'action.
			var sysInputs []message_models.CreateMessageInput
			if len(entries) == 1 {
				entry := entries[0]
				sysInputs = []message_models.CreateMessageInput{
					{
						MessageType: variables.MessageTypeSystem,
						Content:     "",
						Attachments: map[string]any{
							"sys_action": variables.SysActionMemberJoinedThanksTo,
							"actor": map[string]any{
								"id":       callerIdent.ID,
								"username": callerIdent.Username,
							},
							"target": map[string]any{
								"id":       entry.targetLite.ID,
								"username": entry.targetLite.Username,
							},
							"occurred_at_ms": nowMs,
						},
					},
				}
			} else {
				targets := make([]map[string]any, len(entries))
				for i, entry := range entries {
					targets[i] = map[string]any{
						"id":       entry.targetLite.ID,
						"username": entry.targetLite.Username,
					}
				}
				sysInputs = []message_models.CreateMessageInput{
					{
						MessageType: variables.MessageTypeSystem,
						Content:     "",
						Attachments: map[string]any{
							"sys_action": "members_added_batch",
							"actor": map[string]any{
								"id":       callerIdent.ID,
								"username": callerIdent.Username,
							},
							"targets":        targets,
							"count":          len(entries),
							"occurred_at_ms": nowMs,
						},
					},
				}
			}

			// NL-11 : Invalidation de l'aperçu 4-avatars + incrément de révision conv_members_rev
			cache_service.InvalidateConvAvatarPreview(bgCtx, conv.ID)
			cache_service.BumpConvDomainRevision(bgCtx, conv.ID, cache_service.DomainRevConvMembers, nil)

			var identPtr *cache_service.UserIdentity
			if callerIdent.ID != 0 || callerIdent.Username != "" {
				identPtr = &callerIdent
			}
			message_service.CreateSystemMessagesBatchAsync(bgCtx, initiatorID, conv.ID, sysInputs, initiatorMember, &conv, identPtr)

			isCommunity := conv.Type == variables.ConversationTypeCommunityPriv || conv.Type == variables.ConversationTypeCommunityPub
			var preloadedParticipants []int64
			if !isCommunity && len(entries) > 1 {
				if rawParts, errParts := redis.ConvParticipants.SMembers(bgCtx, conv.ID); errParts == nil && len(rawParts) > 0 {
					preloadedParticipants = pkg.ParseInt64List(rawParts)
				}
			}

			for _, entry := range entries {
				isUserOnline := false
				if entry.targetLite.ShowOnlineStatus {
					isUserOnline = cache_service.IsUserOnline(bgCtx, entry.payload.UserID)
				}

				memberView := member_models.MemberView{
					MemberPayload: entry.payload,
					Username:      entry.targetLite.Username,
					IsOnline:      isUserOnline,
				}

				if isCommunity {
					memberView.AvatarCommunityID = entry.targetLite.ProfilePictureID
				} else if entry.targetLite.ProfilePictureID > 0 {
					if avatarView, errMedia := media_service.GenerateMediaViewCascade(bgCtx, entry.targetLite.ProfilePictureID, entry.payload.UserID, 0, initiatorID); errMedia == nil {
						memberView.Avatar = avatarView
					}
				}

				if errBroadcast := realtime_service.BroadcastToConversationWithTypeAndParticipants(bgCtx, conv.ID, conv.Type, "member.added", memberView, preloadedParticipants); errBroadcast != nil {
					numan_log.Warn(bgCtx).Err(errBroadcast).Dep(numan_log.DepWebSocket).ConversationID(conv.ID).TargetUserID(entry.payload.UserID).Msg("member_added_ws_broadcast_failed")
				}
			}

			if len(entries) == 1 {
				if errDist := realtime_service.DistributeToUser(bgCtx, variables.NotificationConversationCreated, conv, entries[0].payload.UserID); errDist != nil {
					numan_log.Warn(bgCtx).Err(errDist).Dep(numan_log.DepWebSocket).ConversationID(conv.ID).TargetUserID(entries[0].payload.UserID).Msg("conversation_created_ws_distribute_failed")
				}
			} else {
				addedIDs := make([]int64, len(entries))
				for i, entry := range entries {
					addedIDs[i] = entry.payload.UserID
				}
				if errDist := realtime_service.DistributeToUsers(bgCtx, variables.NotificationConversationCreated, conv, addedIDs); errDist != nil {
					numan_log.Warn(bgCtx).Err(errDist).Dep(numan_log.DepWebSocket).ConversationID(conv.ID).Msg("conversation_created_ws_distribute_failed")
				}
			}

			if conv.Type == variables.ConversationTypeCommunityPub {
				affected := make([]int64, 0, 1+len(entries))
				affected = append(affected, initiatorID)
				for _, entry := range entries {
					affected = append(affected, entry.payload.UserID)
				}
				if errSync := cache_service.RecordConversationMutation(bgCtx, conv.ID, affected); errSync != nil {
					numan_log.Warn(bgCtx).Err(errSync).Dep(numan_log.DepRedis).ConversationID(conv.ID).Action(numan_log.ActionSync).Msg("conversation_add_member_sync_ledger_record_failed")
				}
			} else if errSync := cache_service.RecordConversationMutationForConversation(bgCtx, conv.ID); errSync != nil {
				numan_log.Warn(bgCtx).Err(errSync).Dep(numan_log.DepRedis).ConversationID(conv.ID).Action(numan_log.ActionSync).Msg("conversation_add_member_sync_ledger_record_failed")
			}
		}(directAdds, callerID, callerMember, conversationPayload)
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
	if touchInCommit {
		if commitActivityErr != nil {
			output.InboxUpdateAt = -1
		} else {
			output.InboxUpdateAt = nowMs
		}
	} else {
		output.InboxUpdateAt = cache_service.TouchInboxActivity(ctx, callerID)
	}

	return output, nil
}
