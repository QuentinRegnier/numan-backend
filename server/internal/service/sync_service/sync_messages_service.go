package sync_service

import (
	"context"
	"net/http"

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

	limit := input.Limit
	if limit <= 0 {
		limit = sync_models.SyncMessagesDefaultLimit
	}
	if limit > sync_models.SyncMessagesMaxLimit {
		limit = sync_models.SyncMessagesMaxLimit
	}

	// ── VAGUE 1 (1 RTT) : MEMBRE L1 + CONVERSATION L1 + LEDGER PAGINÉ (CURSEUR COMPOSÉ ts+id) ──

	initL1 := object_cache_service.GetSyncMessagesInitPaginatedL1(
		ctx,
		input.ConversationID,
		callerID,
		input.SinceMs,
		input.Cursor.TimestampMs,
		input.Cursor.MessageID,
		input.Cursor.Valid,
		limit,
	)

	// Contrôle d'accès Zero-Trust STRICT avant toute exploitation du Ledger.
	if initL1.MemberOK {
		if initL1.Member.Role < variables.MemberRoleNormal {
			return sync_models.SyncMessagesOutput{}, numan_error.NewForbidden(numan_error.CodeForbidden, "Accès refusé : vous êtes banni ou ne faites plus partie de cette conversation.", nil)
		}
	} else {
		if _, errSecurity := security_service.LeftMemberSkipL1(ctx, input.ConversationID, callerID); errSecurity != nil {
			// Error already wrapped by security_service.LeftMemberSkipL1; propagate it without wrapping again.
			return sync_models.SyncMessagesOutput{}, errSecurity
		}
	}

	if initL1.LedgerErr != nil {
		return sync_models.SyncMessagesOutput{}, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Erreur lors de la lecture du ConvMessageLedger",
			initL1.LedgerErr,
		)
	}

	modifiedMessageIDs := initL1.ModifiedMessageIDs
	if len(modifiedMessageIDs) == 0 {
		return sync_models.SyncMessagesOutput{
			Messages: make([]message_models.MessageView, 0),
		}, nil
	}

	// Métadonnées conversation déjà lues en Vague 1 (pour le formatage des avatars Twitch).
	conversationPayload := initL1.Conversation
	if !initL1.ConvOK && initL1.ConvErr != nil {
		numan_log.Warn(ctx).Err(initL1.ConvErr).Dep(numan_log.DepRedis).ConversationID(input.ConversationID).Msg("sync_messages_conv_meta_read_failed")
	}

	// ── VAGUE 2 (1 RTT) : MESSAGES L1 + RÉACTIONS L1 EN PARALLÈLE/PIPELINE ─

	// /!\ On n'utilise pas object_cache_service.GetMessagesView car ce dernier filtre les messages
	// avec "visibility = false". Le client a BESOIN des messages supprimés pour purger son SQLite local.
	l1Payloads, l1Found, missingMessageIDsFromL1, reactionCountsList, userReactionsList :=
		cache_service.GetMessagesAndReactionsBatchL1(ctx, modifiedMessageIDs, callerID)

	// Fallback L3 (PostgreSQL) pour les Cache Misses éventuels (Bypass Mongo pour la sûreté des données mutables).
	var l3MessagesMap map[int64]message_models.MessagePayload
	if len(missingMessageIDsFromL1) > 0 {
		pgMessagesList, errPg := postgres.FuncLoadMessagesByIDs(ctx, missingMessageIDsFromL1)

		if errPg != nil {
			numan_log.Error(ctx).Err(errPg).Dep(numan_log.DepPostgres).ConversationID(input.ConversationID).Msg("sync_messages_l3_rehydrate_failed")
		} else if len(pgMessagesList) > 0 {
			l3MessagesMap = make(map[int64]message_models.MessagePayload, len(pgMessagesList))
			for _, pgMessage := range pgMessagesList {
				l3MessagesMap[pgMessage.ID] = pgMessage
			}
			// Auto-guérison L1 silencieuse groupée en 1 seule goroutine + 1 pipeline Redis.
			go func(msgs []message_models.MessagePayload) {
				backgroundCtx := numan_log.DetachContext(ctx)
				if errSet := object_cache_service.SetMessagesInObjectCacheBatch(backgroundCtx, msgs); errSet != nil {
					numan_log.Warn(backgroundCtx).Err(errSet).Dep(numan_log.DepRedis).Count(len(msgs)).Action(numan_log.ActionHydrate).Msg("sync_messages_l1_heal_failed")
				}
			}(pgMessagesList)
		}
	}

	// ── ASSEMBLAGE DIRECT DES VUES + COLLECTE EXPÉDITEURS UNIQUES ───────────

	nModified := len(modifiedMessageIDs)
	hydratedMessageViews := make([]message_models.MessageView, 0, nModified)
	senderIdxByMsg := make([]int, 0, nModified)

	// Fast-path stack sans map pour <= 8 expéditeurs uniques ; pré-alloue 1 fois au-delà.
	var stackSenders [8]int64
	uniqueSenderIDs := stackSenders[:0]
	var senderIdxMap map[int64]int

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

		// Déduplication des expéditeurs (sentinelle RGPD sender_id == 0 -> deleted_user)
		sid := messagePayload.SenderID
		sIdx := -1
		if sid != 0 {
			if senderIdxMap == nil {
				for j := 0; j < len(uniqueSenderIDs); j++ {
					if uniqueSenderIDs[j] == sid {
						sIdx = j
						break
					}
				}
				if sIdx < 0 {
					if len(uniqueSenderIDs) < len(stackSenders) {
						sIdx = len(uniqueSenderIDs)
						uniqueSenderIDs = append(uniqueSenderIDs, sid)
					} else {
						// Bascule en 1 allocation unique vers slice + map pré-dimensionnées.
						grown := make([]int64, len(uniqueSenderIDs), nModified)
						copy(grown, uniqueSenderIDs)
						uniqueSenderIDs = grown
						senderIdxMap = make(map[int64]int, nModified)
						for j, id := range uniqueSenderIDs {
							senderIdxMap[id] = j
						}
						sIdx = len(uniqueSenderIDs)
						senderIdxMap[sid] = sIdx
						uniqueSenderIDs = append(uniqueSenderIDs, sid)
					}
				}
			} else if idx, exists := senderIdxMap[sid]; exists {
				sIdx = idx
			} else {
				sIdx = len(uniqueSenderIDs)
				senderIdxMap[sid] = sIdx
				uniqueSenderIDs = append(uniqueSenderIDs, sid)
			}
		}

		senderIdxByMsg = append(senderIdxByMsg, sIdx)
		hydratedMessageViews = append(hydratedMessageViews, message_models.MessageView{
			MessagePayload: messagePayload,
			ReactionCounts: reactionCountsList[i],
			UserReaction:   userReactionsList[i],
		})
	}

	if len(hydratedMessageViews) == 0 {
		return sync_models.SyncMessagesOutput{
			Messages: hydratedMessageViews,
		}, nil
	}

	// ── VAGUE 3 (1 RTT) : IDENTITÉS EXPÉDITEURS MINIMALES (+ AVATARS SI GROUPE) ─

	isCommunityConv := conversationPayload.Type == variables.ConversationTypeCommunityPriv ||
		conversationPayload.Type == variables.ConversationTypeCommunityPub

	var (
		sendersSlice      []cache_service.UserIdentity
		sendersFound      []bool
		avatarIdxBySender []int
		avatarViews       []media_models.MediaView
		avatarErrs        []error
	)

	if len(uniqueSenderIDs) > 0 {
		sendersSlice, sendersFound = cache_service.GetUsersIdentitySlice(ctx, uniqueSenderIDs)

		if !isCommunityConv {
			avatarIdxBySender = make([]int, len(uniqueSenderIDs))
			var avatarReqs []media_service.AvatarMediaRequest
			for i, ok := range sendersFound {
				avatarIdxBySender[i] = -1
				if !ok || sendersSlice[i].ProfilePictureID <= 0 {
					continue
				}
				avatarIdxBySender[i] = len(avatarReqs)
				avatarReqs = append(avatarReqs, media_service.AvatarMediaRequest{
					MediaID:  sendersSlice[i].ProfilePictureID,
					AuthorID: uniqueSenderIDs[i],
				})
			}

			// Résolution/signature batch des avatars uniques en 1 RTT (mode non-Twitch)
			if len(avatarReqs) > 0 {
				avatarViews, avatarErrs = media_service.GenerateAvatarViewsBatch(ctx, avatarReqs, callerID)
			}
		}
	}

	// Hydratation en place des champs expéditeur sur hydratedMessageViews
	for i := range hydratedMessageViews {
		sIdx := senderIdxByMsg[i]
		if sIdx < 0 || !sendersFound[sIdx] {
			hydratedMessageViews[i].SenderUsername = message_models.DeletedUserUsername
			hydratedMessageViews[i].SenderIsDeleted = true
			continue
		}
		hydratedMessageViews[i].SenderUsername = sendersSlice[sIdx].Username
		if isCommunityConv {
			hydratedMessageViews[i].SenderAvatarCommunityID = sendersSlice[sIdx].ProfilePictureID // Mode Twitch pour les salons
		} else if aIdx := avatarIdxBySender[sIdx]; aIdx >= 0 && aIdx < len(avatarErrs) && avatarErrs[aIdx] == nil {
			hydratedMessageViews[i].SenderAvatar = avatarViews[aIdx]
		}
	}

	var nextCursor sync_models.SyncMessageCursor
	if len(initL1.LedgerEntries) > 0 {
		last := initL1.LedgerEntries[len(initL1.LedgerEntries)-1]
		nextCursor = sync_models.SyncMessageCursor{
			TimestampMs: last.ScoreMs,
			MessageID:   last.MessageID,
			Valid:       true,
		}
	}

	return sync_models.SyncMessagesOutput{
		Messages:   hydratedMessageViews,
		HasMore:    initL1.HasMore,
		NextCursor: nextCursor,
	}, nil
}
