package member_service

import (
	"context"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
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

	// ── ÉTAPE 1 : CONTRÔLE D'ACCÈS DU DÉCIDEUR (ADMIN OU OWNER) ─────────────
	callerMemberPayload, errSecurity := security_service.LeftMember(ctx, input.ConversationID, callerID)
	if errSecurity != nil {
		// Error already wrapped by security_service.LeftMember; propagate it without wrapping again.
		return member_models.AcceptCommunityRequestOutput{}, errSecurity
	}
	if callerMemberPayload.Role < variables.MemberRoleAdmin {
		return member_models.AcceptCommunityRequestOutput{}, numan_error.NewForbidden(numan_error.CodeForbidden, "Vous devez être administrateur pour accepter une candidature.", nil)
	}

	// ── ÉTAPE 2 : RÉCUPÉRATION DE LA CANDIDATURE (CASCADE L1 -> L2 -> L3) ───
	// Récupération manuelle car security_service.LeftMember bloque par défaut les rôles < 0
	var targetMemberPayload member_models.MemberPayload

	targetMemberPayload, errCache := object_cache_service.GetMemberFromObjectCache(ctx, input.ConversationID, input.TargetUserID)
	if errCache != nil || targetMemberPayload.ID == 0 {
		var errMongo error
		targetMemberPayload, errMongo = mongo.MongoGetMember(ctx, input.ConversationID, input.TargetUserID)

		if errMongo != nil || targetMemberPayload.ID == 0 {
			var errPg error
			targetMemberPayload, errPg = postgres.FuncGetMember(ctx, input.ConversationID, input.TargetUserID)
			if errPg != nil {
				// Error already wrapped by postgres.FuncGetMember; propagate it without wrapping again.
				return member_models.AcceptCommunityRequestOutput{}, errPg
			}
			if targetMemberPayload.ID == 0 {
				return member_models.AcceptCommunityRequestOutput{}, numan_error.NewNotFound(numan_error.CodeNotFound, "Candidature introuvable.", nil)
			}
		}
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

	// ── ÉTAPE 4 : MISE À JOUR SYNCHRONE DES CACHES RAM L1 ───────────────────
	if errSetObj := object_cache_service.SetMemberInObjectCache(ctx, targetMemberPayload); errSetObj != nil {
		numan_log.Warn(ctx).Err(errSetObj).Int64("conversation_id", input.ConversationID).Int64("user_id", targetMemberPayload.UserID).Action(numan_log.ActionUpdate).Msg("Échec de mise à jour L1 Object Cache du membre accepté")
	}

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
	if errSpeed := cache_service.UpdateMemberSpeedCache(ctx, liteMemberRequest); errSpeed != nil {
		numan_log.Warn(ctx).Err(errSpeed).Int64("conversation_id", input.ConversationID).Int64("user_id", targetMemberPayload.UserID).Action(numan_log.ActionUpdate).Msg("Échec de mise à jour L1 Speed Cache du membre accepté")
	}

	// ── ÉTAPE 5 : PERSISTANCE ASYNCHRONE (WRITE-BEHIND) ─────────────────────
	errQueue := redis.EnqueueDB(ctx, targetMemberPayload.ID, input.ConversationID, redis.EntityMembers, redis.ActionUpdate, targetMemberPayload, redis.TargetAll)
	if errQueue != nil {
		// Error already wrapped by redis.EnqueueDB; propagate it without wrapping again.
		return member_models.AcceptCommunityRequestOutput{}, errQueue
	}

	// ── ÉTAPE 5B : INDEX & CROISSANCE RECOMMANDATION COMMUNAUTÉS PUBLIQUES ──
	isPublicCommunity := false
	if convObj, errConv := object_cache_service.GetConversationFromObjectCache(ctx, input.ConversationID); errConv == nil && convObj.ID != 0 {
		isPublicCommunity = convObj.Type == variables.ConversationTypeCommunityPub
	} else {
		var convMeta lite_models.ConvLiteRequest
		if errMeta := redis.ConvMeta.GetObject(ctx, input.ConversationID, &convMeta); errMeta == nil && convMeta.ID != 0 {
			isPublicCommunity = convMeta.Type == variables.ConversationTypeCommunityPub
		}
	}
	if isPublicCommunity {
		added, errIdx := cache_service.AddUserPublicCommunity(ctx, targetMemberPayload.UserID, input.ConversationID)
		if errIdx != nil {
			numan_log.Warn(ctx).Err(errIdx).Int64("conv_id", input.ConversationID).Int64("user_id", targetMemberPayload.UserID).Msg("Échec d'indexation user:public_comms lors de AcceptCommunityRequest")
		} else if added {
			if errGrowth := cache_service.RecordCommunityMemberJoin(ctx, input.ConversationID); errGrowth != nil {
				numan_log.Warn(ctx).Err(errGrowth).Int64("conv_id", input.ConversationID).Msg("Échec d'enregistrement de croissance communauté publique lors de AcceptCommunityRequest")
			}
		}
	}

	// ── ÉTAPE 6 : MESSAGE SYSTÈME ET DIFFUSION WEBSOCKET ────────────────────
	go func() {
		backgroundContext := context.Background()

		if targetUserLite, errLite := cache_service.GetUserLite(backgroundContext, targetMemberPayload.UserID); errLite == nil {

			// A. Publication du message système d'intégration
			callerUserLite, errCaller := cache_service.GetUserLite(backgroundContext, callerID)
			callerUsername := "Unknown User"
			if errCaller == nil {
				callerUsername = callerUserLite.Username
			}

			systemMessageInput := message_models.CreateMessageInput{
				MessageType: variables.MessageTypeSystem,
				Content:     "",
				Attachments: map[string]any{
					"sys_action": variables.SysActionMemberJoined,
					"actor": map[string]any{
						"id":       callerID,
						"username": callerUsername,
					},
					"target": map[string]any{
						"id":       targetMemberPayload.UserID,
						"username": targetUserLite.Username,
					},
				},
			}
			if _, errSysMsg := message_service.CreateMessage(backgroundContext, callerID, input.ConversationID, systemMessageInput, true); errSysMsg != nil {
				numan_log.Warn(backgroundContext).Err(errSysMsg).Int64("conversation_id", input.ConversationID).Int64("user_id", targetMemberPayload.UserID).Msg("Échec de création du message système member.joined")
			}

			// B. Préparation du DTO pour le WebSocket
			conversationPayload, errConvCache := object_cache_service.GetConversationFromObjectCache(backgroundContext, input.ConversationID)
			if errConvCache != nil {
				numan_log.Warn(backgroundContext).Err(errConvCache).Int64("conversation_id", input.ConversationID).Msg("Échec de lecture L1 de la conversation pour le broadcast member.joined")
			}

			memberViewDto := member_models.MemberView{
				MemberPayload: targetMemberPayload,
				Username:      targetUserLite.Username,
				IsOnline:      cache_service.IsUserOnline(backgroundContext, targetMemberPayload.UserID),
			}

			// Gestion des avatars selon le type de conversation
			if conversationPayload.Type == variables.ConversationTypeCommunityPriv || conversationPayload.Type == variables.ConversationTypeCommunityPub {
				memberViewDto.AvatarCommunityID = targetUserLite.ProfilePictureID // Mode Twitch
			} else if targetUserLite.ProfilePictureID > 0 {
				if mediaView, errMedia := media_service.GenerateMediaViewCascade(backgroundContext, targetUserLite.ProfilePictureID, targetMemberPayload.UserID, 0, callerID); errMedia == nil {
					memberViewDto.Avatar = mediaView
				}
			}

			// C. Diffusion WebSocket temps réel
			if errBroadcast := realtime_service.BroadcastToConversation(backgroundContext, input.ConversationID, "member.joined", memberViewDto); errBroadcast != nil {
				numan_log.Warn(backgroundContext).Err(errBroadcast).Int64("conversation_id", input.ConversationID).Int64("user_id", targetMemberPayload.UserID).Msg("Échec de diffusion WebSocket pour member.joined")
			}
		} else {
			numan_log.Warn(backgroundContext).Err(errLite).Int64("conversation_id", input.ConversationID).Int64("user_id", targetMemberPayload.UserID).Msg("Échec de lecture du profil cible pour la diffusion member.joined")
		}
	}()

	// ── ÉTAPE 7 : MARQUAGE D'ACTIVITÉ (DIRTY FLAG) ──────────────────────────
	latestActivityTimestampMs := cache_service.TouchInboxActivity(ctx, callerID)

	return member_models.AcceptCommunityRequestOutput{
		InboxUpdateAt: latestActivityTimestampMs,
	}, nil
}
