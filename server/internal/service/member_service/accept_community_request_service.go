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
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/mongo"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/media_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/message_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/realtime_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/security_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// ############################################################################
// # SERVICE : ACCEPTATION D'UNE CANDIDATURE EN COMMUNAUTÉ
// ############################################################################

// AcceptCommunityRequest valide l'adhésion d'un membre en attente et l'intègre officiellement.
func AcceptCommunityRequest(ctx context.Context, callerID int64, input member_models.AcceptCommunityRequestInput) (member_models.AcceptCommunityRequestOutput, error) {
	if callerID <= 0 {
		return member_models.AcceptCommunityRequestOutput{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'identifiant utilisateur est invalide.", nil)
	}
	if err := input.Validate(); err != nil {
		// Error already wrapped by input.Validate; propagate it without wrapping again.
		return member_models.AcceptCommunityRequestOutput{}, err
	}

	// ── ÉTAPE 1 & 2 : CONTRÔLE D'ACCÈS, CANDIDATURE & CONVERSATION (1 RTT L1 + FALLBACK PARALLÈLE/LOT) ─
	callerMemberPayload, targetMemberPayload, convPayload, convFound, errResolve := resolveCallerTargetAndConvForAccept(ctx, input.ConversationID, callerID, input.TargetUserID)
	if errResolve != nil {
		// Error already wrapped by resolveCallerTargetAndConvForAccept; propagate it without wrapping again.
		return member_models.AcceptCommunityRequestOutput{}, errResolve
	}

	// Règle métier : Vérifier que l'utilisateur est bien en attente d'approbation
	if targetMemberPayload.Role != variables.MemberRolePending {
		return member_models.AcceptCommunityRequestOutput{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Cet utilisateur n'est pas en attente d'approbation.", nil)
	}

	// ── ÉTAPE 3 : APPLICATION DE L'INTÉGRATION ──────────────────────────────
	currentTimeMs := domain.NowMillis()

	targetMemberPayload.Role = variables.MemberRoleNormal
	targetMemberPayload.Settings = member_models.DefaultMemberSettings(variables.ConversationTypeCommunityPub)
	targetMemberPayload.JoinedAt = currentTimeMs
	targetMemberPayload.UpdatedAt = currentTimeMs

	if err := targetMemberPayload.Validate(); err != nil {
		// Error already wrapped by targetMemberPayload.Validate; propagate it without wrapping again.
		return member_models.AcceptCommunityRequestOutput{}, err
	}

	// Détermination du type de conversation (déjà chargé en 1 RTT dans Step 1 si présent en Object Cache)
	isPublicCommunity := false
	hasConvType := false
	convType := 0
	if convFound && convPayload.ID != 0 {
		hasConvType = true
		convType = convPayload.Type
		isPublicCommunity = convPayload.Type == variables.ConversationTypeCommunityPub
	} else {
		var convMeta lite_models.ConvLiteRequest
		if errMeta := redis.ConvMeta.GetObject(ctx, input.ConversationID, &convMeta); errMeta == nil && convMeta.ID != 0 {
			hasConvType = true
			convType = convMeta.Type
			isPublicCommunity = convMeta.Type == variables.ConversationTypeCommunityPub
		}
	}

	// ── ÉTAPE 4, 5 & 7 : ÉCRITURES L1 + ENQUEUE + ACTIVITY FUSIONNÉES EN 1 RTT ─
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

	// targetMemberPayload passait de MemberRolePending (-3, inactif) à MemberRoleNormal (0, actif) :
	// la transition d'état actif est garantie (+1 pour une communauté publique) sans relire ConvMembers.
	speedCommunityDelta := 0
	if isPublicCommunity {
		speedCommunityDelta = 1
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
		SpeedCommunityDelta:       speedCommunityDelta,
		InboxActivityUserID:       callerID,
		TargetInboxActivityUserID: targetMemberPayload.UserID,
		Enqueue:                   &enqueueItem,
		WriteObjectMember:         true,
	})
	if errPipe != nil {
		return member_models.AcceptCommunityRequestOutput{}, numan_error.NewInternal(errPipe)
	}
	if writeRes.SpeedCacheErr != nil {
		numan_log.Warn(ctx).Err(writeRes.SpeedCacheErr).Dep(numan_log.DepRedis).ConversationID(input.ConversationID).TargetUserID(targetMemberPayload.UserID).Action(numan_log.ActionUpdate).Msg("member_accept_speed_cache_update_failed")
	}
	if writeRes.ObjectMemberErr != nil {
		numan_log.Warn(ctx).Err(writeRes.ObjectMemberErr).Dep(numan_log.DepRedis).ConversationID(input.ConversationID).TargetUserID(targetMemberPayload.UserID).Action(numan_log.ActionUpdate).Msg("member_accept_object_cache_update_failed")
	} else if !writeRes.WroteObjectMember {
		if errSetObj := object_cache_service.SetMemberInObjectCache(ctx, targetMemberPayload); errSetObj != nil {
			numan_log.Warn(ctx).Err(errSetObj).Dep(numan_log.DepRedis).ConversationID(input.ConversationID).TargetUserID(targetMemberPayload.UserID).Action(numan_log.ActionUpdate).Msg("member_accept_object_cache_update_failed")
		}
	}

	latestActivityTimestampMs := writeRes.NowMs
	if writeRes.InboxActivityErr != nil {
		numan_log.Warn(ctx).Err(writeRes.InboxActivityErr).Dep(numan_log.DepRedis).TargetUserID(callerID).Msg("inbox_activity_timestamp_update_failed")
		latestActivityTimestampMs = -1
	}

	if writeRes.EnqueueErr != nil {
		// Error already wrapped by EnqueueDB; propagate it without wrapping again.
		return member_models.AcceptCommunityRequestOutput{}, writeRes.EnqueueErr
	}

	// ── ÉTAPE 5B : INDEX & CROISSANCE RECOMMANDATION COMMUNAUTÉS PUBLIQUES ──
	if isPublicCommunity {
		added, errIdx := cache_service.AddUserPublicCommunity(ctx, targetMemberPayload.UserID, input.ConversationID)
		if errIdx != nil {
			numan_log.Warn(ctx).Err(errIdx).Dep(numan_log.DepRedis).ConversationID(input.ConversationID).TargetUserID(targetMemberPayload.UserID).Msg("member_accept_public_comm_index_failed")
		} else if added {
			if errGrowth := cache_service.RecordCommunityMemberJoin(ctx, input.ConversationID); errGrowth != nil {
				numan_log.Warn(ctx).Err(errGrowth).Dep(numan_log.DepRedis).ConversationID(input.ConversationID).Msg("member_accept_community_growth_record_failed")
			}
		}
	}

	// ── ÉTAPE 6 : MESSAGE SYSTÈME ET DIFFUSION WEBSOCKET ────────────────────
	go func(hasConv bool, conv conversation_models.ConversationPayload, hasType bool, resolvedConvType int) {
		backgroundContext := numan_log.DetachContext(ctx)

		var ids [2]int64
		ids[0] = callerID
		ids[1] = targetMemberPayload.UserID
		identities, flags := cache_service.GetUsersIdentitySlice(backgroundContext, ids[:])
		if len(flags) != 2 || !flags[1] {
			numan_log.Warn(backgroundContext).Dep(numan_log.DepRedis).ConversationID(input.ConversationID).TargetUserID(targetMemberPayload.UserID).Msg("member_joined_target_profile_load_failed")
			return
		}

		callerIdentity := cache_service.UserIdentity{ID: callerID, Username: "Unknown User"}
		if flags[0] {
			callerIdentity = identities[0]
			if callerIdentity.Username == "" {
				callerIdentity.Username = "Unknown User"
			}
		}
		targetIdentity := identities[1]

		// A. Publication du message système d'intégration (préchargé : 0 relecture membre/conv/sender/TouchInbox)
		systemMessageInput := message_models.CreateMessageInput{
			MessageType: variables.MessageTypeSystem,
			Content:     "",
			Attachments: map[string]any{
				"sys_action": variables.SysActionMemberJoined,
				"actor": map[string]any{
					"id":       callerID,
					"username": callerIdentity.Username,
				},
				"target": map[string]any{
					"id":       targetMemberPayload.UserID,
					"username": targetIdentity.Username,
				},
			},
		}
		var convPtr *conversation_models.ConversationPayload
		if hasConv && conv.ID != 0 {
			convPtr = &conv
		}
		message_service.CreateSystemMessagePreloadedWithConvType(backgroundContext, callerID, input.ConversationID, systemMessageInput, callerMemberPayload, convPtr, &callerIdentity, true)

		// B. Préparation du DTO pour le WebSocket
		if !hasType {
			if fetchedConv, errConvCache := object_cache_service.GetConversationFromObjectCache(backgroundContext, input.ConversationID); errConvCache != nil {
				numan_log.Warn(backgroundContext).Err(errConvCache).Dep(numan_log.DepRedis).ConversationID(input.ConversationID).Msg("member_joined_conversation_cache_read_failed")
			} else if fetchedConv.ID != 0 {
				resolvedConvType = fetchedConv.Type
				hasType = true
			}
		}

		memberViewDto := member_models.MemberView{
			MemberPayload: targetMemberPayload,
			Username:      targetIdentity.Username,
			IsOnline:      cache_service.IsUserOnline(backgroundContext, targetMemberPayload.UserID),
		}

		// Gestion des avatars selon le type de conversation
		if resolvedConvType == variables.ConversationTypeCommunityPriv || resolvedConvType == variables.ConversationTypeCommunityPub {
			memberViewDto.AvatarCommunityID = targetIdentity.ProfilePictureID // Mode Twitch
		} else if targetIdentity.ProfilePictureID > 0 {
			if mediaView, errMedia := media_service.GenerateMediaViewCascade(backgroundContext, targetIdentity.ProfilePictureID, targetMemberPayload.UserID, 0, callerID); errMedia == nil {
				memberViewDto.Avatar = mediaView
			}
		}

		// C. Diffusion WebSocket temps réel (réutilise le type déjà connu sans relire l'Object Cache)
		var errBroadcast error
		if hasType {
			errBroadcast = realtime_service.BroadcastToConversationWithTypeAndParticipants(backgroundContext, input.ConversationID, resolvedConvType, "member.joined", memberViewDto, nil)
		} else {
			errBroadcast = realtime_service.BroadcastToConversation(backgroundContext, input.ConversationID, "member.joined", memberViewDto)
		}
		if errBroadcast != nil {
			numan_log.Warn(backgroundContext).Err(errBroadcast).Dep(numan_log.DepWebSocket).ConversationID(input.ConversationID).TargetUserID(targetMemberPayload.UserID).Msg("member_joined_ws_broadcast_failed")
		}
	}(convFound && convPayload.ID != 0, convPayload, hasConvType, convType)

	return member_models.AcceptCommunityRequestOutput{
		InboxUpdateAt: latestActivityTimestampMs,
	}, nil
}

// resolveCallerTargetAndConvForAccept charge en 1 RTT ObjectClient MGET [caller, target, conv],
// puis résout tout cache miss L1 via lot Mongo $in / PostgreSQL batch (ou fallback parallèle si Mongo est fake/absent),
// en vérifiant les droits administrateur de callerID et l'existence de la candidature targetUserID (rôle quelconque, ex: Pending).
func resolveCallerTargetAndConvForAccept(
	ctx context.Context,
	conversationID int64,
	callerID int64,
	targetUserID int64,
) (
	callerMember member_models.MemberPayload,
	targetMember member_models.MemberPayload,
	convPayload conversation_models.ConversationPayload,
	convFound bool,
	err error,
) {
	callerRaw, cRawFound, targetRaw, tRawFound, convRaw, cvRawFound, _ := redis.BatchGetTwoMembersAndConversation(ctx, conversationID, callerID, targetUserID)

	var callerCached, targetCached bool
	if cRawFound {
		var m member_models.MemberPayload
		if errUn := redis.UnmarshalMsgPackString(callerRaw, &m); errUn == nil && m.ID != 0 {
			callerCached = true
			if m.Role < variables.MemberRoleNormal {
				return member_models.MemberPayload{}, member_models.MemberPayload{}, conversation_models.ConversationPayload{}, false, numan_error.NewForbidden(numan_error.CodeForbidden, "Accès refusé : vous êtes banni ou ne faites plus partie de cette conversation.", nil)
			}
			callerMember = m
		}
	}
	if tRawFound {
		var m member_models.MemberPayload
		if errUn := redis.UnmarshalMsgPackString(targetRaw, &m); errUn == nil && m.ID != 0 {
			targetCached = true
			targetMember = m
		}
	}
	if cvRawFound {
		var c conversation_models.ConversationPayload
		if errUn := redis.UnmarshalMsgPackString(convRaw, &c); errUn == nil && c.ID != 0 {
			convPayload = c
			convFound = true
		}
	}

	if callerCached && targetCached {
		if callerMember.Role < variables.MemberRoleAdmin {
			return member_models.MemberPayload{}, member_models.MemberPayload{}, convPayload, convFound, numan_error.NewForbidden(numan_error.CodeForbidden, "Vous devez être administrateur pour accepter une candidature.", nil)
		}
		return callerMember, targetMember, convPayload, convFound, nil
	}

	if !callerCached && !targetCached {
		if mongo.Members != nil && mongo.Members.DB != nil {
			var callerFoundL2, targetFoundL2 bool
			if mCaller, cOK, mTarget, tOK, errMongo := mongo.MongoLoadMembersByIDsForMutation(ctx, conversationID, callerID, targetUserID); errMongo == nil {
				if cOK && mCaller.ID != 0 {
					callerMember = mCaller
					callerFoundL2 = true
				}
				if tOK && mTarget.ID != 0 {
					targetMember = mTarget
					targetFoundL2 = true
				}
			}

			// Fail-fast sur les droits de l'appelant si déjà résolu depuis L2
			if callerFoundL2 {
				if callerMember.Role < variables.MemberRoleNormal {
					return member_models.MemberPayload{}, member_models.MemberPayload{}, convPayload, convFound, numan_error.NewForbidden(numan_error.CodeForbidden, "Accès refusé : vous êtes banni ou ne faites plus partie de cette conversation.", nil)
				}
				if callerMember.Role < variables.MemberRoleAdmin {
					return member_models.MemberPayload{}, member_models.MemberPayload{}, convPayload, convFound, numan_error.NewForbidden(numan_error.CodeForbidden, "Vous devez être administrateur pour accepter une candidature.", nil)
				}
			}

			if !callerFoundL2 || !targetFoundL2 {
				var missingIDs [2]int64
				nMiss := 0
				if !callerFoundL2 {
					missingIDs[nMiss] = callerID
					nMiss++
				}
				if !targetFoundL2 {
					missingIDs[nMiss] = targetUserID
					nMiss++
				}
				pgMap, errPg := postgres.FuncLoadMembersByIDsBatch(ctx, conversationID, missingIDs[:nMiss])
				if errPg != nil {
					// Error already wrapped by postgres.FuncLoadMembersByIDsBatch; propagate it without wrapping again.
					return member_models.MemberPayload{}, member_models.MemberPayload{}, convPayload, convFound, errPg
				}
				if !callerFoundL2 {
					if pgC, ok := pgMap[callerID]; ok && pgC.ID != 0 {
						callerMember = pgC
						callerFoundL2 = true
						// Auto-guérison L1 + L2 pour caller (qui n'est pas muté)
						if errSet := object_cache_service.SetMemberInObjectCache(ctx, callerMember); errSet != nil {
							numan_log.Warn(ctx).Err(errSet).Dep(numan_log.DepRedis).ConversationID(conversationID).Action(numan_log.ActionHydrate).Msg("left_member_l1_heal_from_l3_failed")
						}
						go func(mem member_models.MemberPayload) {
							bgCtx := numan_log.DetachContext(ctx)
							if errQ := redis.EnqueueDB(bgCtx, mem.ID, mem.ConversationID, redis.EntityMembers, redis.ActionUpdate, mem, redis.TargetMongo); errQ != nil {
								numan_log.Warn(bgCtx).Err(errQ).Dep(numan_log.DepRedis).ConversationID(mem.ConversationID).Action(numan_log.ActionHydrate).Msg("left_member_l2_heal_enqueue_failed")
							}
						}(callerMember)
					}
				}
				if !targetFoundL2 {
					if pgT, ok := pgMap[targetUserID]; ok && pgT.ID != 0 {
						targetMember = pgT
						targetFoundL2 = true
					}
				}
			}

			if !callerFoundL2 {
				return member_models.MemberPayload{}, member_models.MemberPayload{}, convPayload, convFound, numan_error.NewForbidden(numan_error.CodeForbidden, "Accès refusé : vous n'êtes pas membre de cette conversation.", nil)
			}
			if callerMember.Role < variables.MemberRoleNormal {
				return member_models.MemberPayload{}, member_models.MemberPayload{}, convPayload, convFound, numan_error.NewForbidden(numan_error.CodeForbidden, "Accès refusé : vous êtes banni ou ne faites plus partie de cette conversation.", nil)
			}
			if callerMember.Role < variables.MemberRoleAdmin {
				return member_models.MemberPayload{}, member_models.MemberPayload{}, convPayload, convFound, numan_error.NewForbidden(numan_error.CodeForbidden, "Vous devez être administrateur pour accepter une candidature.", nil)
			}
			if !targetFoundL2 {
				return member_models.MemberPayload{}, member_models.MemberPayload{}, convPayload, convFound, numan_error.NewNotFound(numan_error.CodeNotFound, "Candidature introuvable.", nil)
			}
			return callerMember, targetMember, convPayload, convFound, nil
		}

		// Double miss L1 sans MongoDB réel (ex: fake Mongo ou L3 uniquement) : exécution parallèle L2/L3.
		var (
			errCaller error
			errTarget error
			wg        sync.WaitGroup
		)
		wg.Add(2)
		go func() {
			defer wg.Done()
			callerMember, errCaller = security_service.LeftMemberRoleCheck(ctx, conversationID, callerID)
		}()
		go func() {
			defer wg.Done()
			targetMember, errTarget = loadTargetMemberFallback(ctx, conversationID, targetUserID)
		}()
		wg.Wait()

		if errCaller != nil {
			// Error already wrapped by security_service.LeftMemberRoleCheck; propagate it without wrapping again.
			return member_models.MemberPayload{}, member_models.MemberPayload{}, convPayload, convFound, errCaller
		}
		if callerMember.Role < variables.MemberRoleAdmin {
			return member_models.MemberPayload{}, member_models.MemberPayload{}, convPayload, convFound, numan_error.NewForbidden(numan_error.CodeForbidden, "Vous devez être administrateur pour accepter une candidature.", nil)
		}
		if errTarget != nil {
			return member_models.MemberPayload{}, member_models.MemberPayload{}, convPayload, convFound, errTarget
		}
		return callerMember, targetMember, convPayload, convFound, nil
	}

	if !callerCached {
		var errCaller error
		callerMember, errCaller = security_service.LeftMemberRoleCheck(ctx, conversationID, callerID)
		if errCaller != nil {
			// Error already wrapped by security_service.LeftMemberRoleCheck; propagate it without wrapping again.
			return member_models.MemberPayload{}, member_models.MemberPayload{}, convPayload, convFound, errCaller
		}
	}
	if callerMember.Role < variables.MemberRoleAdmin {
		return member_models.MemberPayload{}, member_models.MemberPayload{}, convPayload, convFound, numan_error.NewForbidden(numan_error.CodeForbidden, "Vous devez être administrateur pour accepter une candidature.", nil)
	}

	if !targetCached {
		var errTarget error
		targetMember, errTarget = loadTargetMemberFallback(ctx, conversationID, targetUserID)
		if errTarget != nil {
			return member_models.MemberPayload{}, member_models.MemberPayload{}, convPayload, convFound, errTarget
		}
	}

	return callerMember, targetMember, convPayload, convFound, nil
}

func loadTargetMemberFallback(ctx context.Context, conversationID, targetUserID int64) (member_models.MemberPayload, error) {
	targetMemberPayload, errMongo := mongo.MongoGetMember(ctx, conversationID, targetUserID)
	if errMongo == nil && targetMemberPayload.ID != 0 {
		return targetMemberPayload, nil
	}

	targetMemberPayload, errPg := postgres.FuncGetMember(ctx, conversationID, targetUserID)
	if errPg != nil {
		// Error already wrapped by postgres.FuncGetMember; propagate it without wrapping again.
		return member_models.MemberPayload{}, errPg
	}
	if targetMemberPayload.ID == 0 {
		return member_models.MemberPayload{}, numan_error.NewNotFound(numan_error.CodeNotFound, "Candidature introuvable.", nil)
	}
	return targetMemberPayload, nil
}
