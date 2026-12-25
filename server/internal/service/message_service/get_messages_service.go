package message_service

import (
	"context"
	"sync"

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

	// ── ÉTAPE 1 & 2 : PIPELINE L1 MEMBRE + CONVERSATION (1 RTT) & FALLBACKS ─

	callerMemberPayload, memberOK, conversationPayload, convOK := object_cache_service.GetMemberAndConversationL1(ctx, input.ConversationID, callerID)

	if memberOK && callerMemberPayload.Role < variables.MemberRoleNormal {
		return nil, numan_error.NewForbidden(numan_error.CodeForbidden, "Accès refusé : vous êtes banni ou ne faites plus partie de cette conversation.", nil)
	}

	loadConvFallback := func() (conversation_models.ConversationPayload, error) {
		conv, errMongo := mongo.MongoGetConversation(ctx, input.ConversationID)
		if errMongo != nil || conv.ID == 0 {
			var errPg error
			conv, errPg = postgres.FuncGetConversation(ctx, input.ConversationID)
			if errPg != nil {
				// Error already wrapped by postgres.FuncGetConversation; propagate it without wrapping again.
				return conversation_models.ConversationPayload{}, errPg
			}
			if conv.ID == 0 {
				return conversation_models.ConversationPayload{}, numan_error.NewNotFound(numan_error.CodeNotFound, "Conversation introuvable.", nil)
			}

			// AUTO-GUÉRISON L3 -> L2 (Asynchrone via Queue)
			go func(c conversation_models.ConversationPayload) {
				bgCtx := numan_log.DetachContext(ctx)
				if errSync := redis.EnqueueDB(bgCtx, c.ID, c.ID, redis.EntityConversation, redis.ActionUpdate, c, redis.TargetMongo); errSync != nil {
					numan_log.Warn(bgCtx).Err(errSync).Dep(numan_log.DepRedis).ConversationID(c.ID).Action(numan_log.ActionSync).Msg("conversation_mongo_rehydrate_enqueue_failed")
				}
			}(conv)
		}

		// AUTO-GUÉRISON L3/L2 -> L1 (Immédiate en RAM)
		if errSetConv := object_cache_service.SetConversationInObjectCache(ctx, conv); errSetConv != nil {
			numan_log.Warn(ctx).Err(errSetConv).Dep(numan_log.DepRedis).ConversationID(conv.ID).Action(numan_log.ActionHydrate).Msg("conversation_cache_rehydrate_failed")
		}
		return conv, nil
	}

	if !memberOK && !convOK {
		// Cache L1 froid : recouvre la vérification membre (sans re-lecture L1) et le chargement conversation en 1 vague.
		var (
			errSecurity error
			errConv     error
			wgInit      sync.WaitGroup
		)
		wgInit.Add(2)
		go func() {
			defer wgInit.Done()
			callerMemberPayload, errSecurity = security_service.LeftMemberSkipL1(ctx, input.ConversationID, callerID)
		}()
		go func() {
			defer wgInit.Done()
			conversationPayload, errConv = loadConvFallback()
		}()
		wgInit.Wait()
		if errSecurity != nil {
			return nil, errSecurity
		}
		if errConv != nil {
			return nil, errConv
		}
	} else {
		if !memberOK {
			var errSecurity error
			callerMemberPayload, errSecurity = security_service.LeftMemberSkipL1(ctx, input.ConversationID, callerID)
			if errSecurity != nil {
				// Error already wrapped by security_service.LeftMemberSkipL1; propagate it without wrapping again.
				return nil, errSecurity
			}
		}
		if !convOK {
			var errConv error
			conversationPayload, errConv = loadConvFallback()
			if errConv != nil {
				return nil, errConv
			}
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

	// Filtrage préalable des messages visibles afin de batcher les lectures L1 en 2 RTT au lieu de 3×N RTT.
	filteredIndices := make([]int, 0, len(messagesPayloadList))
	filteredMsgIDs := make([]int64, 0, len(messagesPayloadList))
	uniqueSenderIDs := make([]int64, 0, 8)
	var seenSenders map[int64]struct{}

	for i := range messagesPayloadList {
		// FILTRE MÉTIER : Ignorer les messages systèmes si la conversation l'exige
		if mustHideSystemMessages && messagesPayloadList[i].MessageType == variables.MessageTypeSystem {
			continue
		}
		filteredIndices = append(filteredIndices, i)
		filteredMsgIDs = append(filteredMsgIDs, messagesPayloadList[i].ID)
		sid := messagesPayloadList[i].SenderID
		if sid > 0 {
			if seenSenders != nil {
				if _, exists := seenSenders[sid]; !exists {
					seenSenders[sid] = struct{}{}
					uniqueSenderIDs = append(uniqueSenderIDs, sid)
				}
			} else {
				found := false
				for _, existing := range uniqueSenderIDs {
					if existing == sid {
						found = true
						break
					}
				}
				if !found {
					uniqueSenderIDs = append(uniqueSenderIDs, sid)
					if len(uniqueSenderIDs) > 8 {
						seenSenders = make(map[int64]struct{}, len(messagesPayloadList))
						for _, id := range uniqueSenderIDs {
							seenSenders[id] = struct{}{}
						}
					}
				}
			}
		}
	}

	if len(filteredIndices) == 0 {
		return []message_models.MessageView{}, nil
	}

	// Batch parallèle : identités expéditeurs uniques (Username + ProfilePictureID) + compteurs/réactions utilisateur (L1)
	isCommunityConv := conversationPayload.Type == variables.ConversationTypeCommunityPriv || conversationPayload.Type == variables.ConversationTypeCommunityPub
	var (
		sendersSlice       []cache_service.UserIdentity
		sendersOK          []bool
		senderAvatars      []media_models.MediaView
		senderLiteByIdx    map[int64]int
		reactionCountsList []map[string]int
		userReactionsList  []string
		wgHydrate          sync.WaitGroup
	)

	wgHydrate.Add(1)
	go func() {
		defer wgHydrate.Done()
		reactionCountsList, userReactionsList = cache_service.GetMessagesReactionsBatch(ctx, filteredMsgIDs, callerID)
	}()

	if len(uniqueSenderIDs) > 0 {
		wgHydrate.Add(1)
		go func() {
			defer wgHydrate.Done()
			sendersSlice, sendersOK = cache_service.GetUsersIdentitySlice(ctx, uniqueSenderIDs)
		}()
	}
	wgHydrate.Wait()

	if len(uniqueSenderIDs) > 0 {
		if !isCommunityConv {
			senderAvatars = make([]media_models.MediaView, len(uniqueSenderIDs))
			avatarReqs := make([]media_service.AvatarMediaRequest, 0, len(uniqueSenderIDs))
			avatarSenderIdx := make([]int, 0, len(uniqueSenderIDs))
			for idx, uid := range uniqueSenderIDs {
				if sendersOK[idx] && sendersSlice[idx].ProfilePictureID > 0 {
					avatarReqs = append(avatarReqs, media_service.AvatarMediaRequest{
						MediaID:  sendersSlice[idx].ProfilePictureID,
						AuthorID: uid,
					})
					avatarSenderIdx = append(avatarSenderIdx, idx)
				}
			}
			if len(avatarReqs) > 0 {
				views, errs := media_service.GenerateAvatarViewsBatch(ctx, avatarReqs, callerID)
				for i, idx := range avatarSenderIdx {
					if i < len(errs) && errs[i] == nil {
						senderAvatars[idx] = views[i]
					}
				}
			}
		}
		if len(uniqueSenderIDs) > 8 {
			senderLiteByIdx = make(map[int64]int, len(uniqueSenderIDs))
			for idx, uid := range uniqueSenderIDs {
				senderLiteByIdx[uid] = idx
			}
		}
	}

	hydratedMessageViews := make([]message_models.MessageView, 0, len(filteredIndices))

	for pos, i := range filteredIndices {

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
		} else {
			senderIdx := -1
			if senderLiteByIdx != nil {
				if idx, ok := senderLiteByIdx[messagesPayloadList[i].SenderID]; ok {
					senderIdx = idx
				}
			} else {
				for idx, uid := range uniqueSenderIDs {
					if uid == messagesPayloadList[i].SenderID {
						senderIdx = idx
						break
					}
				}
			}
			if senderIdx >= 0 && sendersOK[senderIdx] {
				resolvedSenderUsername = sendersSlice[senderIdx].Username
				if isCommunityConv {
					resolvedSenderAvatarCommunityID = sendersSlice[senderIdx].ProfilePictureID // Mode Twitch (Idéal pour grandes communautés)
				} else {
					resolvedSenderAvatar = senderAvatars[senderIdx]
				}
			} else {
				resolvedSenderUsername = message_models.DeletedUserUsername
				resolvedSenderIsDeleted = true
			}
		}

		// D. Assemblage de la vue finale
		hydratedMessageViews = append(hydratedMessageViews, message_models.MessageView{
			MessagePayload:          messagesPayloadList[i],
			SenderUsername:          resolvedSenderUsername,
			SenderIsDeleted:         resolvedSenderIsDeleted,
			SenderAvatar:            resolvedSenderAvatar,
			SenderAvatarCommunityID: resolvedSenderAvatarCommunityID,
			ReactionCounts:          reactionCountsList[pos],
			UserReaction:            userReactionsList[pos],
		})
	}

	return hydratedMessageViews, nil
}
