package conversation_service

import (
	"context"
	"net/http"
	"sync"
	"time"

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
	"github.com/QuentinRegnier/numan-backend/server/internal/service/media_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/message_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/realtime_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/security_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// ############################################################################
// # SERVICE : REJOINDRE UN GROUPE / UNE COMMUNAUTÉ
// ############################################################################

// JoinGroup gère l'intégration d'un utilisateur à une conversation existante.
// Elle supporte 3 accès : Interne (Communauté), Externe (Lien URL), ou Invitation (MP).
func JoinGroup(ctx context.Context, callerID int64, input conversation_models.JoinGroupInput) (conversation_models.JoinGroupOutput, error) {
	if callerID <= 0 {
		return conversation_models.JoinGroupOutput{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'identifiant utilisateur est invalide.", nil)
	}
	if err := input.Validate(); err != nil {
		// Error already wrapped by input.Validate; propagate it without wrapping again.
		return conversation_models.JoinGroupOutput{}, err
	}

	// ── ÉTAPE 1 : LECTURE PIPELINÉE L1 (MEMBRE + GROUPE EN 1 RTT) & FALLBACKS ─
	memberPayload, memberFoundL1, conversationPayload, convFoundL1 := object_cache_service.GetMemberAndConversationL1(ctx, input.ConversationID, callerID)

	var (
		convHydratedFromFallback bool
		convPersistedToL1        bool
		pgMemberChecked          bool
		pgMemberDone             bool
		pgMemberResult           member_models.MemberPayload
		pgMemberErr              error
		pgMemberWG               sync.WaitGroup
	)
	defer func() {
		if pgMemberChecked && !pgMemberDone {
			pgMemberWG.Wait()
		}
		if convHydratedFromFallback && !convPersistedToL1 && conversationPayload.ID != 0 {
			if errSet := object_cache_service.SetConversationInObjectCache(ctx, conversationPayload); errSet != nil {
				numan_log.Warn(ctx).Err(errSet).Dep(numan_log.DepRedis).ConversationID(conversationPayload.ID).Action(numan_log.ActionHydrate).Msg("join_group_conversation_cache_rehydrate_failed")
			}
		}
	}()

	if !convFoundL1 || conversationPayload.ID == 0 {
		// Recouvrement parallèle : si le membre est également absent de L1, on lance la lecture
		// L3 en lecture seule en parallèle du fallback L2/L3 de la conversation (économise 1 RTT BDD).
		if !memberFoundL1 {
			pgMemberChecked = true
			pgMemberWG.Add(1)
			go func() {
				defer pgMemberWG.Done()
				pgMemberResult, pgMemberErr = postgres.FuncGetMember(ctx, input.ConversationID, callerID)
			}()
		}

		var errMongo error
		conversationPayload, errMongo = mongo.MongoGetConversation(ctx, input.ConversationID)

		if errMongo != nil || conversationPayload.ID == 0 {
			var errPostgres error
			conversationPayload, errPostgres = postgres.FuncGetConversation(ctx, input.ConversationID)
			if errPostgres != nil {
				if appErr, ok := numan_error.AsAppError(errPostgres); ok && appErr.HTTPStatus >= http.StatusInternalServerError {
					// Error already wrapped by postgres.FuncGetConversation; propagate it without wrapping again.
					return conversation_models.JoinGroupOutput{}, errPostgres
				}
				return conversation_models.JoinGroupOutput{}, numan_error.NewNotFound(numan_error.CodeNotFound, "La conversation n'existe pas ou a été supprimée.", nil)
			}
			if conversationPayload.ID == 0 {
				return conversation_models.JoinGroupOutput{}, numan_error.NewNotFound(numan_error.CodeNotFound, "La conversation n'existe pas ou a été supprimée.", nil)
			}

			// PROMOTION L3 -> L2 (Mongo Asynchrone)
			go func(c conversation_models.ConversationPayload) {
				bgCtx := numan_log.DetachContext(ctx)
				if errQueue := redis.EnqueueDB(bgCtx, c.ID, c.ID, redis.EntityConversation, redis.ActionUpdate, c, redis.TargetMongo); errQueue != nil {
					numan_log.Warn(bgCtx).Err(errQueue).Dep(numan_log.DepRedis).ConversationID(c.ID).Action(numan_log.ActionSync).Msg("join_group_conversation_mongo_rehydrate_enqueue_failed")
				}
			}(conversationPayload)
		}

		// La promotion L1 de la conversation sera fusionnée dans le pipeline d'écriture (ou via defer en cas d'erreur précoce).
		convHydratedFromFallback = true
	}

	// ── ÉTAPE 2 : VÉRIFICATIONS MÉTIER DE BASE ───────────────────────────────
	if conversationPayload.Type == variables.ConversationTypeDirect {
		return conversation_models.JoinGroupOutput{}, numan_error.NewForbidden(numan_error.CodeForbidden, "Impossible de rejoindre un message privé existant.", nil)
	}

	// ── ÉTAPE 3 : BARRIÈRE DE SÉCURITÉ (ROUTAGE D'ACCÈS) ─────────────────────
	if input.Internal {
		// Accès interne libre (Communauté)
		if conversationPayload.Type != variables.ConversationTypeCommunityPub && conversationPayload.Type != variables.ConversationTypeCommunityPriv {
			return conversation_models.JoinGroupOutput{}, numan_error.NewForbidden(numan_error.CodeForbidden, "Seules les communautés peuvent être rejointes de manière interne.", nil)
		}
		if conversationPayload.Settings.JoinApprovalRequired {
			return conversation_models.JoinGroupOutput{}, numan_error.NewForbidden(numan_error.CodeForbidden, "Cette communauté nécessite une approbation, vous ne pouvez pas la rejoindre directement.", nil)
		}
	} else if input.External {
		// Accès par lien d'invitation externe (URL Web)
		if conversationPayload.Type != variables.ConversationTypeCommunityPub && conversationPayload.Type != variables.ConversationTypeCommunityPriv {
			return conversation_models.JoinGroupOutput{}, numan_error.NewForbidden(numan_error.CodeForbidden, "L'accès via lien externe est réservé aux communautés.", nil)
		}
		if conversationPayload.Settings.JoinWithLinkDuration != 0 && domain.NowMillis() >= conversationPayload.Settings.JoinWithLinkDuration {
			return conversation_models.JoinGroupOutput{}, numan_error.NewForbidden(numan_error.CodeForbidden, "Le lien d'invitation a expiré.", nil)
		}
	} else {
		// Accès intra-plateforme par message d'invitation privé
		if input.InviteMsgID == 0 {
			return conversation_models.JoinGroupOutput{}, numan_error.NewForbidden(numan_error.CodeForbidden, "Une invitation est requise pour rejoindre ce groupe privé.", nil)
		}

		inviteMessagePayload, errSecurity := security_service.LeftMessage(ctx, input.InviteMsgID, callerID)
		if errSecurity != nil {
			// Error already wrapped by security_service.LeftMessage; propagate it without wrapping again.
			return conversation_models.JoinGroupOutput{}, errSecurity
		}

		if inviteMessagePayload.MessageType != variables.MessageTypeInvite {
			return conversation_models.JoinGroupOutput{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Le message fourni n'est pas une invitation valide.", nil)
		}

		if inviteMessagePayload.Attachments == nil {
			return conversation_models.JoinGroupOutput{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'invitation est corrompue (aucune cible).", nil)
		}

		targetConvRaw, exists := inviteMessagePayload.Attachments["conversation_id"]
		if !exists {
			return conversation_models.JoinGroupOutput{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'invitation est invalide (cible manquante).", nil)
		}

		var targetConversationID int64
		switch v := targetConvRaw.(type) {
		case float64:
			targetConversationID = int64(v)
		case int64:
			targetConversationID = v
		}

		if targetConversationID != input.ConversationID {
			return conversation_models.JoinGroupOutput{}, numan_error.NewForbidden(numan_error.CodeForbidden, "L'invitation ne correspond pas à ce groupe.", nil)
		}
	}

	// ── ÉTAPE 4 : VÉRIFICATION DU STATUT DU MEMBRE (L1 -> L3) ───────────────
	var isAnUpdateOfExistingMember bool

	if !memberFoundL1 || memberPayload.ID == 0 {
		if pgMemberChecked {
			pgMemberWG.Wait()
			pgMemberDone = true
			if pgMemberErr == nil && pgMemberResult.ID != 0 {
				memberPayload = pgMemberResult
			}
		} else {
			memberPg, errPgMem := postgres.FuncGetMember(ctx, input.ConversationID, callerID)
			if errPgMem == nil && memberPg.ID != 0 {
				memberPayload = memberPg
			}
		}
	}

	if memberPayload.ID != 0 {
		if memberPayload.Role == variables.MemberRoleBanned {
			return conversation_models.JoinGroupOutput{}, numan_error.NewForbidden(numan_error.CodeForbidden, "Vous avez été banni de ce groupe.", nil)
		}
		if memberPayload.Role == -3 { // État interne temporaire (En attente d'approbation)
			return conversation_models.JoinGroupOutput{}, numan_error.NewConflict(numan_error.CodeConflict, "Votre demande d'intégration est déjà en attente d'approbation.", nil)
		}
		if memberPayload.Role >= variables.MemberRoleNormal {
			return conversation_models.JoinGroupOutput{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Vous faites déjà partie de ce groupe.", nil)
		}

		// Si l'utilisateur avait quitté (-1) ou a été refusé auparavant (-4),
		// il peut faire une nouvelle demande. C'est une simple mise à jour (UPDATE) et non une création.
		isAnUpdateOfExistingMember = true
	}

	// ── ÉTAPE 5 : VÉRIFICATION DES RÈGLES DE MODÉRATION ─────────────────────
	assignedRole := variables.MemberRoleNormal
	if conversationPayload.Settings.JoinApprovalRequired {
		assignedRole = variables.MemberRolePending // Statut temporaire : En attente
	}

	// ── ÉTAPE 6 : HYDRATATION DU MODÈLE DE DONNÉES ──────────────────────────
	currentTime := domain.NowTime()
	nowMs := domain.TimeToMillis(currentTime)

	if !isAnUpdateOfExistingMember {
		memberPayload = member_models.MemberPayload{
			ID:                pkg.GenerateID(),
			ConversationID:    input.ConversationID,
			UserID:            callerID,
			Role:              assignedRole,
			Settings:          member_models.DefaultMemberSettings(conversationPayload.Type),
			JoinedAt:          nowMs,
			UnreadCount:       0,
			FrozenMessageID:   0,
			LastReadMessageID: 0,
			CreatedAt:         nowMs,
			UpdatedAt:         nowMs,
		}
	} else {
		memberPayload.Role = assignedRole
		memberPayload.JoinedAt = nowMs
		memberPayload.UpdatedAt = nowMs
		memberPayload.FrozenMessageID = 0
	}

	if err := memberPayload.Validate(); err != nil {
		// Error already wrapped by memberPayload.Validate; propagate it without wrapping again.
		return conversation_models.JoinGroupOutput{}, err
	}

	// ── ÉTAPE 7, 8, 8B & 10 : ÉCRITURES L1 + ENQUEUE + RECO + ACTIVITY EN 1 RTT ─
	memberLiteRequest := lite_models.MemberLiteRequest{
		ConversationID:    memberPayload.ConversationID,
		UserID:            memberPayload.UserID,
		Role:              memberPayload.Role,
		Settings:          service.ToMemberSettingsLite(memberPayload.Settings),
		UnreadCount:       memberPayload.UnreadCount,
		FrozenMessageID:   memberPayload.FrozenMessageID,
		LastReadMessageID: memberPayload.LastReadMessageID,
		JoinedAt:          memberPayload.JoinedAt,
	}

	var stackBuf [256]byte
	memberLiteRaw := lite_models.AppendMemberLiteMsgPack(stackBuf[:0], &memberLiteRequest)

	dbAction := redis.ActionCreate
	if isAnUpdateOfExistingMember {
		dbAction = redis.ActionUpdate
	}
	enqueueItem := redis.EnqueueItem{
		ID:           memberPayload.ID,
		PartitionKey: input.ConversationID,
		Entity:       redis.EntityMembers,
		Action:       dbAction,
		Data:         memberPayload,
		Target:       redis.TargetAll,
	}

	isPublicNormal := conversationPayload.Type == variables.ConversationTypeCommunityPub && assignedRole == variables.MemberRoleNormal
	var growthDateBucket string
	var growthTTL time.Duration
	if isPublicNormal {
		growthDateBucket = cache_service.CommunityRecoDateBucket(currentTime)
		growthTTL = variables.CommunityRecoTelemetryTTL
		if growthTTL <= 0 {
			growthTTL = 8 * 24 * time.Hour
		}
	}

	fetchSpeedComm := conversationPayload.Type == variables.ConversationTypeCommunityPub && assignedRole >= 0

	var objConvData any
	if convHydratedFromFallback {
		objConvData = conversationPayload
	}

	writeRes, errPipe := redis.ExecJoinGroupCorePipeline(ctx, redis.JoinGroupCorePipelineOpts{
		ConversationID:      input.ConversationID,
		UserID:              callerID,
		MemberLiteRaw:       memberLiteRaw,
		AddParticipant:      assignedRole >= variables.MemberRoleNormal,
		LastMessageID:       conversationPayload.LastMessageID,
		MaxInboxSize:        100,
		NowMs:               nowMs,
		RecordPublicComm:    isPublicNormal,
		GrowthDateBucket:    growthDateBucket,
		GrowthTTL:           growthTTL,
		FetchSpeedCommunity: fetchSpeedComm,
		Enqueue:             &enqueueItem,
		ObjectMemberData:    memberPayload,
		ObjectConvData:      objConvData,
	})
	if errPipe != nil {
		if writeRes.EnqueueErr != nil {
			return conversation_models.JoinGroupOutput{}, writeRes.EnqueueErr
		}
		return conversation_models.JoinGroupOutput{}, numan_error.NewInternal(errPipe)
	}

	if writeRes.ObjectConvErr != nil {
		numan_log.Warn(ctx).Err(writeRes.ObjectConvErr).Dep(numan_log.DepRedis).ConversationID(conversationPayload.ID).Action(numan_log.ActionHydrate).Msg("join_group_conversation_cache_rehydrate_failed")
	}
	if writeRes.ObjectMemberErr != nil {
		numan_log.Warn(ctx).Err(writeRes.ObjectMemberErr).Dep(numan_log.DepRedis).ConversationID(input.ConversationID).Msg("join_group_member_object_cache_set_failed")
	}

	// Repli Object Pool dédié (architecture Redis multi-tier)
	needObjConv := convHydratedFromFallback && !writeRes.WroteObjectConv
	needObjMember := !writeRes.WroteObjectMember
	if needObjConv && needObjMember {
		if errSetObj := object_cache_service.SetConversationAndMembersInObjectCache(ctx, conversationPayload, memberPayload); errSetObj != nil {
			numan_log.Warn(ctx).Err(errSetObj).Dep(numan_log.DepRedis).ConversationID(input.ConversationID).Msg("join_group_member_object_cache_set_failed")
		}
	} else if needObjMember {
		if errSetMem := object_cache_service.SetMemberInObjectCache(ctx, memberPayload); errSetMem != nil {
			numan_log.Warn(ctx).Err(errSetMem).Dep(numan_log.DepRedis).ConversationID(input.ConversationID).Msg("join_group_member_object_cache_set_failed")
		}
	} else if needObjConv {
		if errSetConv := object_cache_service.SetConversationInObjectCache(ctx, conversationPayload); errSetConv != nil {
			numan_log.Warn(ctx).Err(errSetConv).Dep(numan_log.DepRedis).ConversationID(conversationPayload.ID).Action(numan_log.ActionHydrate).Msg("join_group_conversation_cache_rehydrate_failed")
		}
	}
	convPersistedToL1 = true

	if writeRes.InboxErr != nil {
		numan_log.Warn(ctx).Err(writeRes.InboxErr).Dep(numan_log.DepRedis).ConversationID(conversationPayload.ID).Msg("join_group_inbox_add_failed")
	}
	if writeRes.SpeedCacheErr != nil {
		if isAnUpdateOfExistingMember {
			numan_log.Warn(ctx).Err(writeRes.SpeedCacheErr).Dep(numan_log.DepRedis).ConversationID(input.ConversationID).Msg("join_group_member_speed_cache_update_failed")
		} else {
			numan_log.Warn(ctx).Err(writeRes.SpeedCacheErr).Dep(numan_log.DepRedis).ConversationID(input.ConversationID).Msg("join_group_member_speed_cache_add_failed")
		}
	}
	if fetchSpeedComm && writeRes.SpeedCommFound && len(writeRes.SpeedCommRaw) > 0 {
		var commLite lite_models.CommunityLiteRequest
		if errUn := redis.UnmarshalMsgPackString(writeRes.SpeedCommRaw, &commLite); errUn == nil && commLite.ID != 0 {
			commLite.MemberCount++
			if errSet := redis.SpeedCommunity.SetObjectInt64(ctx, commLite.ID, commLite); errSet != nil {
				numan_log.Warn(ctx).Err(errSet).Dep(numan_log.DepRedis).ConversationID(conversationPayload.ID).Msg("speed_community_member_count_update_failed")
			}
		}
	}

	if writeRes.EnqueueErr != nil {
		// Error already wrapped by redis.EnqueueDB; propagate it without wrapping again.
		return conversation_models.JoinGroupOutput{}, writeRes.EnqueueErr
	}

	if writeRes.PublicCommErr != nil {
		numan_log.Warn(ctx).Err(writeRes.PublicCommErr).Dep(numan_log.DepRedis).ConversationID(conversationPayload.ID).Msg("join_group_public_comm_index_failed")
	}
	if writeRes.GrowthErr != nil {
		numan_log.Warn(ctx).Err(writeRes.GrowthErr).Dep(numan_log.DepRedis).ConversationID(conversationPayload.ID).Msg("join_group_community_growth_record_failed")
	}

	latestActivityTimestampMs := writeRes.NowMs
	if writeRes.InboxActivityErr != nil {
		numan_log.Warn(ctx).Err(writeRes.InboxActivityErr).Dep(numan_log.DepRedis).TargetUserID(callerID).Msg("inbox_activity_timestamp_update_failed")
		latestActivityTimestampMs = -1
	}

	// ── ÉTAPE 9 : ÉVÉNEMENTS SYSTÈMES ET WEBSOCKETS (ENTRÉE DIRECTE ONLY) ──
	if assignedRole == variables.MemberRoleNormal {
		convCopy := conversationPayload
		memCopy := memberPayload
		go func() {
			backgroundContext := numan_log.DetachContext(ctx)

			var ids [1]int64
			ids[0] = callerID
			identities, flags := cache_service.GetUsersIdentitySlice(backgroundContext, ids[:])
			if len(flags) != 1 || !flags[0] {
				return
			}
			callerIdentity := identities[0]

			// A. Publication du message système d'intégration (préchargé : 0 relecture membre/conv/sender/TouchInbox)
			systemMessageInput := message_models.CreateMessageInput{
				MessageType: variables.MessageTypeSystem,
				Content:     "",
				Attachments: map[string]any{
					"sys_action": variables.SysActionMemberJoinedWithLink,
					"actor": map[string]any{
						"id":       callerID,
						"username": callerIdentity.Username,
					},
				},
			}
			message_service.CreateSystemMessagePreloadedWithConvType(
				backgroundContext,
				callerID,
				input.ConversationID,
				systemMessageInput,
				memCopy,
				&convCopy,
				&callerIdentity,
				true,
			)

			// B. Hydratation DTO pour le WebSocket
			memberView := member_models.MemberView{
				MemberPayload: memCopy,
				Username:      callerIdentity.Username,
				IsOnline:      cache_service.IsUserOnline(backgroundContext, callerID),
			}

			if convCopy.Type == variables.ConversationTypeCommunityPriv || convCopy.Type == variables.ConversationTypeCommunityPub {
				memberView.AvatarCommunityID = callerIdentity.ProfilePictureID // Mode Twitch pour les commus
			} else if callerIdentity.ProfilePictureID > 0 {
				if mediaView, errMedia := media_service.GenerateMediaViewCascade(backgroundContext, callerIdentity.ProfilePictureID, callerID, 0, callerID); errMedia == nil {
					memberView.Avatar = mediaView
				}
			}

			// C. Diffusion WebSocket temps réel (sans relire la conversation en L1)
			if errBroadcast := realtime_service.BroadcastToConversationWithTypeAndParticipants(backgroundContext, input.ConversationID, convCopy.Type, "member.joined", memberView, nil); errBroadcast != nil {
				numan_log.Warn(backgroundContext).Err(errBroadcast).Dep(numan_log.DepWebSocket).ConversationID(input.ConversationID).Msg("join_group_ws_broadcast_failed")
			}
		}()
	}

	return conversation_models.JoinGroupOutput{
		InboxUpdateAt: latestActivityTimestampMs,
	}, nil
}
