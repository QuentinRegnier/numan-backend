package message_service

import (
	"context"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/conversation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/media_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/message_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/mongo"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/media_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/security_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// ############################################################################
// # SERVICE : RÉCUPÉRATION DES MESSAGES (HISTORIQUE)
// ############################################################################

// GetMessages récupère l'historique d'une conversation avec une hydratation riche (Avatars, pseudos, réactions).
func GetMessages(ctx context.Context, callerID int64, input message_models.GetMessagesInput) ([]message_models.MessageView, error) {
	if callerID <= 0 {
		return nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'identifiant utilisateur est invalide.", nil)
	}
	if err := input.Validate(); err != nil {
		// Error already wrapped by input.Validate; propagate it without wrapping again.
		return nil, err
	}
	if input.Limit == 0 {
		input.Limit = 50
	}
	if input.Direction == "" {
		input.Direction = "top"
	}

	// ── ÉTAPE 1 : CONTRÔLE D'ACCÈS (SÉCURITÉ ZERO-TRUST) ────────────────────

	callerMemberPayload, errSecurity := security_service.LeftMember(ctx, input.ConversationID, callerID)
	if errSecurity != nil {
		// Error already wrapped by security_service.LeftMember; propagate it without wrapping again.
		return nil, errSecurity
	}
	if callerMemberPayload.Role < variables.MemberRoleNormal {
		return nil, numan_error.NewForbidden(numan_error.CodeForbidden, "Vous ne faites pas partie de cette conversation.", nil)
	}

	// ── ÉTAPE 2 : RÉCUPÉRATION DE LA CONVERSATION (CASCADE L1 -> L2 -> L3) ──

	conversationPayload, errCache := object_cache_service.GetConversationFromObjectCache(ctx, input.ConversationID)

	if errCache != nil || conversationPayload.ID == 0 {
		var errMongo error
		conversationPayload, errMongo = mongo.MongoGetConversation(ctx, input.ConversationID)

		if errMongo != nil || conversationPayload.ID == 0 {
			var errPg error
			conversationPayload, errPg = postgres.FuncGetConversation(ctx, input.ConversationID)
			if errPg != nil {
				// Error already wrapped by postgres.FuncGetConversation; propagate it without wrapping again.
				return nil, errPg
			}
			if conversationPayload.ID == 0 {
				return nil, numan_error.NewNotFound(numan_error.CodeNotFound, "Conversation introuvable.", nil)
			}

			// AUTO-GUÉRISON L3 -> L2 (Asynchrone via Queue)
			go func(c conversation_models.ConversationPayload) {
				bgCtx := numan_log.DetachContext(ctx)
				if errSync := redis.EnqueueDB(bgCtx, c.ID, c.ID, redis.EntityConversation, redis.ActionUpdate, c, redis.TargetMongo); errSync != nil {
					numan_log.Warn(bgCtx).Err(errSync).Dep(numan_log.DepRedis).ConversationID(c.ID).Action(numan_log.ActionSync).Msg("conversation_mongo_rehydrate_enqueue_failed")
				}
			}(conversationPayload)
		}

		// AUTO-GUÉRISON L3/L2 -> L1 (Immédiate en RAM)
		if errSetConv := object_cache_service.SetConversationInObjectCache(ctx, conversationPayload); errSetConv != nil {
			numan_log.Warn(ctx).Err(errSetConv).Dep(numan_log.DepRedis).ConversationID(conversationPayload.ID).Action(numan_log.ActionHydrate).Msg("conversation_cache_rehydrate_failed")
		}
	}

	mustHideSystemMessages := conversationPayload.Settings.HideSystemMessages

	// ── ÉTAPE 3 : RÉSOLUTION D'INDEX (QUELS MESSAGES CHARGER ?) ─────────────

	messageIDsList, errIndex := cache_service.GetMessageIDsFromSpeedCache(ctx, input.ConversationID, input.OffsetID, input.Limit, input.Direction, callerMemberPayload.FrozenMessageID)
	if errIndex != nil {
		// Error already wrapped by cache_service.GetMessageIDsFromSpeedCache; propagate it without wrapping again.
		return nil, errIndex
	}
	if len(messageIDsList) == 0 {
		return []message_models.MessageView{}, nil
	}

	// ── ÉTAPE 4 : HYDRATATION MASSIVE DES PAYLOADS (L1 -> L2 -> L3) ─────────

	messagesPayloadList, errHydration := object_cache_service.GetMessagesView(ctx, messageIDsList)
	if errHydration != nil {
		return nil, numan_error.NewInternal(errHydration)
	}

	// ── ÉTAPE 5 : ASSEMBLAGE DES VUES (MÉDIAS, PSEUDOS & RÉACTIONS) ─────────

	hydratedMessageViews := make([]message_models.MessageView, 0, len(messagesPayloadList))

	for i := range messagesPayloadList {

		// FILTRE MÉTIER : Ignorer les messages systèmes si la conversation l'exige
		if mustHideSystemMessages && messagesPayloadList[i].MessageType == variables.MessageTypeSystem {
			continue
		}

		// A. Hydratation de l'image rattachée (Sceau Cryptographique HMAC) ou placeholder média purgé (RGPD)
		if messagesPayloadList[i].Attachments != nil {
			if isUnavailable, _ := messagesPayloadList[i].Attachments["media_unavailable"].(bool); isUnavailable {
				if _, hasPlaceholder := messagesPayloadList[i].Attachments["placeholder"]; !hasPlaceholder {
					messagesPayloadList[i].Attachments["placeholder"] = "[media_unavailable]"
				}
			} else if rawMediaID, exists := messagesPayloadList[i].Attachments["media_id"]; exists {
				var targetMediaID int64
				switch parsedValue := rawMediaID.(type) {
				case float64:
					targetMediaID = int64(parsedValue)
				case int64:
					targetMediaID = parsedValue
				}

				if targetMediaID > 0 {
					if mediaView, errMedia := media_service.GenerateMediaViewCascade(ctx, targetMediaID, messagesPayloadList[i].SenderID, messagesPayloadList[i].ID, callerID); errMedia == nil {
						messagesPayloadList[i].Attachments["media_view"] = mediaView
					} else {
						messagesPayloadList[i].Attachments["media_unavailable"] = true
						messagesPayloadList[i].Attachments["placeholder"] = "[media_unavailable]"
					}
				}
			}
		}

		// A.bis Hydratation du widget (Widget Message)
		if messagesPayloadList[i].MessageType == variables.MessageTypeWidget {
			HydrateWidgetMedia(ctx, &messagesPayloadList[i], callerID)
		}

		// B. Hydratation de l'expéditeur (Pseudo et Avatar — sentinelle RGPD sender_id == 0 -> deleted_user)
		var resolvedSenderUsername string
		var resolvedSenderIsDeleted bool
		var resolvedSenderAvatar media_models.MediaView
		var resolvedSenderAvatarCommunityID int64

		if messagesPayloadList[i].SenderID == 0 {
			resolvedSenderUsername = message_models.DeletedUserUsername
			resolvedSenderIsDeleted = true
		} else if senderUserLite, errLite := cache_service.GetUserLite(ctx, messagesPayloadList[i].SenderID); errLite == nil {
			resolvedSenderUsername = senderUserLite.Username

			if conversationPayload.Type == variables.ConversationTypeCommunityPriv || conversationPayload.Type == variables.ConversationTypeCommunityPub {
				resolvedSenderAvatarCommunityID = senderUserLite.ProfilePictureID // Mode Twitch (Idéal pour grandes communautés)
			} else if senderUserLite.ProfilePictureID > 0 {
				// Mode Classique : URL HMAC
				if avatarView, errAvatar := media_service.GenerateMediaViewCascade(ctx, senderUserLite.ProfilePictureID, messagesPayloadList[i].SenderID, 0, callerID); errAvatar == nil {
					resolvedSenderAvatar = avatarView
				}
			}
		} else {
			resolvedSenderUsername = message_models.DeletedUserUsername
			resolvedSenderIsDeleted = true
		}

		// C. Hydratation des Réactions (Fast Path O(1) depuis RAM)
		reactionCountsMap, errCounts := cache_service.GetMessageReactionCounts(ctx, messagesPayloadList[i].ID)
		if errCounts != nil {
			numan_log.Warn(ctx).Err(errCounts).Dep(numan_log.DepRedis).MessageID(messagesPayloadList[i].ID).ConversationID(input.ConversationID).Msg("message_reaction_counts_cache_read_failed")
		}
		userSpecificReaction, errUserReact := cache_service.GetUserReaction(ctx, messagesPayloadList[i].ID, callerID)
		if errUserReact != nil {
			numan_log.Warn(ctx).Err(errUserReact).Dep(numan_log.DepRedis).MessageID(messagesPayloadList[i].ID).Msg("message_user_reaction_cache_read_failed")
		}

		// D. Assemblage de la vue finale
		hydratedMessageViews = append(hydratedMessageViews, message_models.MessageView{
			MessagePayload:          messagesPayloadList[i],
			SenderUsername:          resolvedSenderUsername,
			SenderIsDeleted:         resolvedSenderIsDeleted,
			SenderAvatar:            resolvedSenderAvatar,
			SenderAvatarCommunityID: resolvedSenderAvatarCommunityID,
			ReactionCounts:          reactionCountsMap,
			UserReaction:            userSpecificReaction,
		})
	}

	return hydratedMessageViews, nil
}
