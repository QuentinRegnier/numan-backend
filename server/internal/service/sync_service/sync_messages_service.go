package sync_service

import (
	"context"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/media_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/message_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/sync_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/media_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/message_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/security_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// ############################################################################
// # SERVICE : SYNCHRONISATION DES MESSAGES MUTÉS
// ############################################################################

// SyncMessages récupère les payloads frais et hydratés des messages ayant muté
// depuis sinceMs (Création, Édition, Soft Delete).
func SyncMessages(ctx context.Context, callerID int64, input sync_models.SyncMessagesInput) (sync_models.SyncMessagesOutput, error) {
	if callerID <= 0 {
		return sync_models.SyncMessagesOutput{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'identifiant utilisateur est invalide.", nil)
	}
	if err := input.Validate(); err != nil {
		// Error already wrapped by sync_models.SyncMessagesInput.Validate; propagate it without wrapping again.
		return sync_models.SyncMessagesOutput{}, err
	}

	// ── ÉTAPE 1 : CONTRÔLE D'ACCÈS ZERO-TRUST (CASCADE) ─────────────────────

	_, errSecurity := security_service.LeftMember(ctx, input.ConversationID, callerID)
	if errSecurity != nil {
		// Error already wrapped by security_service.LeftMember; propagate it without wrapping again.
		return sync_models.SyncMessagesOutput{}, errSecurity
	}

	// ── ÉTAPE 2 : RÉCUPÉRATION DES ID MUTÉS (O(log N) RAM L1) ───────────────

	modifiedMessageIDs, errCache := cache_service.GetModifiedMessageIDs(ctx, input.ConversationID, input.SinceMs)
	if errCache != nil {
		// Error already wrapped by cache_service.GetModifiedMessageIDs; propagate it without wrapping again.
		return sync_models.SyncMessagesOutput{}, errCache
	}

	if len(modifiedMessageIDs) == 0 {
		return sync_models.SyncMessagesOutput{
			Messages: make([]message_models.MessageView, 0),
		}, nil
	}

	// ── ÉTAPE 3 : RÉCUPÉRATION MASSIVE DES MESSAGES (L1 -> L3) ──────────────

	// On récupère le type de la conversation pour le formatage des avatars Twitch.
	conversationPayload, errConv := object_cache_service.GetConversationFromObjectCache(ctx, input.ConversationID)
	if errConv != nil {
		numan_log.Warn(ctx).Err(errConv).Dep(numan_log.DepRedis).ConversationID(input.ConversationID).Msg("sync_messages_conv_meta_read_failed")
	}

	// A. Lecture batchée de l'Object Cache (L1) en 1 seul RTT (MGET), sans allocation de map.
	// /!\ On n'utilise pas object_cache_service.GetMessagesView car ce dernier filtre les messages
	// avec "visibility = false". Le client a BESOIN des messages supprimés pour purger son SQLite local.
	l1Payloads, l1Found, missingMessageIDsFromL1 := object_cache_service.GetMessagesFromObjectCacheBatchAligned(ctx, modifiedMessageIDs)

	// B. Fallback L3 (PostgreSQL) pour les Cache Misses éventuels (Bypass Mongo pour la sûreté des données mutables)
	var l3MessagesMap map[int64]message_models.MessagePayload
	if len(missingMessageIDsFromL1) > 0 {
		pgMessagesList, errPg := postgres.FuncLoadMessagesByIDs(ctx, missingMessageIDsFromL1)

		if errPg != nil {
			numan_log.Error(ctx).Err(errPg).Dep(numan_log.DepPostgres).ConversationID(input.ConversationID).Msg("sync_messages_l3_rehydrate_failed")
		} else if len(pgMessagesList) > 0 {
			l3MessagesMap = make(map[int64]message_models.MessagePayload, len(pgMessagesList))
			for _, pgMessage := range pgMessagesList {
				l3MessagesMap[pgMessage.ID] = pgMessage

				// Auto-guérison L1 silencieuse
				go func(payload message_models.MessagePayload) {
					backgroundCtx := numan_log.DetachContext(ctx)
					if errSet := object_cache_service.SetMessageInObjectCache(backgroundCtx, payload); errSet != nil {
						numan_log.Warn(backgroundCtx).Err(errSet).Dep(numan_log.DepRedis).MessageID(payload.ID).Action(numan_log.ActionHydrate).Msg("sync_messages_l1_heal_failed")
					}
				}(pgMessage)
			}
		}
	}

	// ── ÉTAPE 4 : ASSEMBLAGE ET HYDRATATION BATCHÉE DES VUES (DTO) ──────────

	// 4.1 Collecte ordonnée des messages résolus + hydratation pièces jointes / widgets
	resolvedMessages := make([]message_models.MessagePayload, 0, len(modifiedMessageIDs))
	resolvedMessageIDs := make([]int64, 0, len(modifiedMessageIDs))

	for i, messageID := range modifiedMessageIDs {
		var messagePayload message_models.MessagePayload
		var isMessageResolved bool
		if l1Found[i] {
			messagePayload = l1Payloads[i]
			isMessageResolved = true
		} else if l3MessagesMap != nil {
			messagePayload, isMessageResolved = l3MessagesMap[messageID]
		}
		if !isMessageResolved {
			continue
		}

		// A. Hydratation de l'image rattachée avec signature HMAC (S3/MinIO) ou placeholder média purgé (RGPD)
		if messagePayload.Attachments != nil {
			if isUnavailable, _ := messagePayload.Attachments["media_unavailable"].(bool); isUnavailable {
				if _, hasPlaceholder := messagePayload.Attachments["placeholder"]; !hasPlaceholder {
					messagePayload.Attachments["placeholder"] = "[media_unavailable]"
				}
			} else if rawMediaID, hasMedia := messagePayload.Attachments["media_id"]; hasMedia {
				var targetMediaID int64

				switch parsedValue := rawMediaID.(type) {
				case float64:
					targetMediaID = int64(parsedValue)
				case int64:
					targetMediaID = parsedValue
				}

				if targetMediaID > 0 {
					if mediaView, errMedia := media_service.GenerateMediaViewCascade(ctx, targetMediaID, messagePayload.SenderID, messagePayload.ID, callerID); errMedia == nil {
						messagePayload.Attachments["media_view"] = mediaView
					} else {
						messagePayload.Attachments["media_unavailable"] = true
						messagePayload.Attachments["placeholder"] = "[media_unavailable]"
					}
				}
			}
		}

		// A.bis Hydratation du widget (Widget Message)
		if messagePayload.MessageType == variables.MessageTypeWidget {
			message_service.HydrateWidgetMedia(ctx, &messagePayload, callerID)
		}

		resolvedMessages = append(resolvedMessages, messagePayload)
		resolvedMessageIDs = append(resolvedMessageIDs, messagePayload.ID)
	}

	if len(resolvedMessages) == 0 {
		return sync_models.SyncMessagesOutput{
			Messages: make([]message_models.MessageView, 0),
		}, nil
	}

	// 4.2 Déduplication et chargement batch des expéditeurs en 1 RTT (sentinelle RGPD sender_id == 0 -> deleted_user)
	// Fast-path stack sans map pour <= 8 expéditeurs uniques (majorité des conversations).
	var stackSenders [8]int64
	uniqueSenderIDs := stackSenders[:0]
	var senderIdxMap map[int64]int
	senderIdxByMsg := make([]int, len(resolvedMessages))

	for i, msg := range resolvedMessages {
		if msg.SenderID == 0 {
			senderIdxByMsg[i] = -1
			continue
		}
		if senderIdxMap == nil {
			idx := -1
			for j := 0; j < len(uniqueSenderIDs); j++ {
				if uniqueSenderIDs[j] == msg.SenderID {
					idx = j
					break
				}
			}
			if idx >= 0 {
				senderIdxByMsg[i] = idx
				continue
			}
			if len(uniqueSenderIDs) < len(stackSenders) {
				senderIdxByMsg[i] = len(uniqueSenderIDs)
				uniqueSenderIDs = append(uniqueSenderIDs, msg.SenderID)
				continue
			}
			senderIdxMap = make(map[int64]int, len(resolvedMessages))
			for j, id := range uniqueSenderIDs {
				senderIdxMap[id] = j
			}
		}
		if idx, exists := senderIdxMap[msg.SenderID]; exists {
			senderIdxByMsg[i] = idx
		} else {
			idx = len(uniqueSenderIDs)
			senderIdxMap[msg.SenderID] = idx
			uniqueSenderIDs = append(uniqueSenderIDs, msg.SenderID)
			senderIdxByMsg[i] = idx
		}
	}

	isCommunityConv := conversationPayload.Type == variables.ConversationTypeCommunityPriv ||
		conversationPayload.Type == variables.ConversationTypeCommunityPub

	var senders []struct {
		Username         string
		ProfilePictureID int64
		Found            bool
	}
	var avatarIdxBySender []int
	var avatarViews []media_models.MediaView
	var avatarErrs []error

	if len(uniqueSenderIDs) > 0 {
		sendersLite, sendersFound := cache_service.GetUsersLiteSlice(ctx, uniqueSenderIDs)
		senders = make([]struct {
			Username         string
			ProfilePictureID int64
			Found            bool
		}, len(uniqueSenderIDs))
		avatarIdxBySender = make([]int, len(uniqueSenderIDs))
		var avatarReqs []media_service.AvatarMediaRequest

		for i, ok := range sendersFound {
			avatarIdxBySender[i] = -1
			if !ok {
				continue
			}
			senders[i].Username = sendersLite[i].Username
			senders[i].ProfilePictureID = sendersLite[i].ProfilePictureID
			senders[i].Found = true
			if !isCommunityConv && sendersLite[i].ProfilePictureID > 0 {
				avatarIdxBySender[i] = len(avatarReqs)
				avatarReqs = append(avatarReqs, media_service.AvatarMediaRequest{
					MediaID:  sendersLite[i].ProfilePictureID,
					AuthorID: uniqueSenderIDs[i],
				})
			}
		}

		// 4.3 Résolution/signature batch des avatars uniques en 1 RTT (mode non-Twitch)
		if len(avatarReqs) > 0 {
			avatarViews, avatarErrs = media_service.GenerateAvatarViewsBatch(ctx, avatarReqs, callerID)
		}
	}

	// 4.4 Chargement batch des réactions (compteurs + réaction callerID) en 1 RTT (Pipeline Redis)
	reactionCountsList, userReactionsList := cache_service.GetMessagesReactionsBatch(ctx, resolvedMessageIDs, callerID)

	// 4.5 Composition finale des DTOs (pré-allouée)
	hydratedMessageViews := make([]message_models.MessageView, len(resolvedMessages))
	for i, messagePayload := range resolvedMessages {
		var resolvedSenderUsername string
		var resolvedSenderIsDeleted bool
		var resolvedSenderAvatar media_models.MediaView
		var resolvedSenderAvatarCommunityID int64

		sIdx := senderIdxByMsg[i]
		if sIdx < 0 || !senders[sIdx].Found {
			resolvedSenderUsername = message_models.DeletedUserUsername
			resolvedSenderIsDeleted = true
		} else {
			resolvedSenderUsername = senders[sIdx].Username
			if isCommunityConv {
				resolvedSenderAvatarCommunityID = senders[sIdx].ProfilePictureID // Mode Twitch pour les salons
			} else if aIdx := avatarIdxBySender[sIdx]; aIdx >= 0 && aIdx < len(avatarErrs) && avatarErrs[aIdx] == nil {
				resolvedSenderAvatar = avatarViews[aIdx]
			}
		}

		hydratedMessageViews[i] = message_models.MessageView{
			MessagePayload:          messagePayload,
			SenderUsername:          resolvedSenderUsername,
			SenderIsDeleted:         resolvedSenderIsDeleted,
			SenderAvatar:            resolvedSenderAvatar,
			SenderAvatarCommunityID: resolvedSenderAvatarCommunityID,
			ReactionCounts:          reactionCountsList[i],
			UserReaction:            userReactionsList[i],
		}
	}

	return sync_models.SyncMessagesOutput{
		Messages: hydratedMessageViews,
	}, nil
}
