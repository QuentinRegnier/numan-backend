package cache_service

import (
	"context"
	"fmt"
	"net/http"
	"sort"
	"strconv"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/conversation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/member_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/mongo"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/vmihailenco/msgpack/v5"
)

// ############################################################################
// # DTOs ET MODÈLES DU SPEED CACHE CONVERSATIONNEL
// ############################################################################

// InboxItemView est la structure consolidée renvoyée à l'API pour l'Inbox.
type InboxItemView struct {
	Conversation lite_models.ConvLiteRequest   `json:"conversation"`
	Member       lite_models.MemberLiteRequest `json:"member"`
}

// ############################################################################
// # SERVICE : LECTURE ET ASSEMBLAGE DE L'INBOX HYBRIDE (L1 -> L3)
// ############################################################################

// GetInboxView assemble l'Inbox hybride (SPEED Cache L1 -> Postgres L3).
func GetInboxView(ctx context.Context, userID int64, paginationLimit int64, paginationOffset int64) ([]InboxItemView, error) {

	// ── ÉTAPE 1 : LECTURE DU ZSET INBOX (L1) ────────────────────────────────
	conversationIDStringsList, errRedisInbox := redis.UserInbox.ZRevRange(ctx, userID, paginationOffset, paginationOffset+paginationLimit-1)
	if errRedisInbox != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible de lire l'inbox depuis le cache.",
			errRedisInbox,
		)
	}

	if len(conversationIDStringsList) == 0 {
		return []InboxItemView{}, nil
	}

	extractedConversationIDs := pkg.ParseInt64List(conversationIDStringsList)

	// ── ÉTAPE 2 : MGET MASSIF SUR LES MÉTADONNÉES DE CONVERSATION (CONVMETA) ─
	metaGetResult, errMetaGet := redis.ConvMeta.GetMany(ctx, extractedConversationIDs)
	var missingConversationIDs []int64

	if errMetaGet != nil {
		numan_log.Warn(ctx).Err(errMetaGet).Dep(numan_log.DepRedis).Msg("inbox_conv_meta_mget_failed")
		missingConversationIDs = extractedConversationIDs // Tout est manquant
		metaGetResult = &redis.GetManyResult{Found: make(map[int64][]byte)}
	} else {
		for _, missingID := range metaGetResult.MissingIDs {
			missingConversationIDs = append(missingConversationIDs, missingID)
		}
	}

	// ── ÉTAPE 3 : MGET MASSIF SUR LES MEMBRES (CONVMEMBERS) ─────────────────
	var memberCompositeKeysList []any
	for _, conversationID := range extractedConversationIDs {
		// Clé composite encapsulée (ex: "convID:userID")
		memberCompositeKeysList = append(memberCompositeKeysList, fmt.Sprintf("%d:%d", conversationID, userID))
	}

	memberValuesList, errMemberGet := redis.ConvMembers.MGet(ctx, memberCompositeKeysList...)

	if errMemberGet != nil {
		numan_log.Warn(ctx).Err(errMemberGet).Dep(numan_log.DepRedis).Msg("inbox_conv_members_mget_failed")
	}

	foundMetasMap := make(map[int64]lite_models.ConvLiteRequest)
	foundMembersMap := make(map[int64]lite_models.MemberLiteRequest)
	var missingMemberIDs []int64

	// Désérialisation des métadonnées de conversations
	for conversationID, binaryData := range metaGetResult.Found {
		var metaPayload lite_models.ConvLiteRequest
		if errUnmarshal := msgpack.Unmarshal(binaryData, &metaPayload); errUnmarshal == nil {
			foundMetasMap[conversationID] = metaPayload
		} else {
			numan_log.Warn(ctx).Err(errUnmarshal).Dep(numan_log.DepRedis).ConversationID(conversationID).Msg("conv_meta_unmarshal_failed")
			missingConversationIDs = append(missingConversationIDs, conversationID)
		}
	}

	// Désérialisation des objets Membres
	for index, rawMemberValue := range memberValuesList {
		currentConvID := extractedConversationIDs[index]

		if rawMemberValue != nil {
			if stringValue, ok := rawMemberValue.(string); ok {
				var memberPayload lite_models.MemberLiteRequest
				if errUnmarshal := msgpack.Unmarshal([]byte(stringValue), &memberPayload); errUnmarshal == nil {
					foundMembersMap[currentConvID] = memberPayload
					continue
				} else {
					numan_log.Warn(ctx).Err(errUnmarshal).Dep(numan_log.DepRedis).ConversationID(currentConvID).Msg("conv_member_unmarshal_failed")
				}
			}
		}
		missingMemberIDs = append(missingMemberIDs, currentConvID)
	}

	// ── ÉTAPE 4 : FALLBACK POSTGRES (AUTO-GUÉRISON SI DONNÉES MANQUANTES) ────
	uniquesMissingMap := make(map[int64]bool)
	for _, missingID := range missingConversationIDs {
		uniquesMissingMap[missingID] = true
	}
	for _, missingID := range missingMemberIDs {
		uniquesMissingMap[missingID] = true
	}

	var aggregatedMissingIDs []int64
	for missingID := range uniquesMissingMap {
		aggregatedMissingIDs = append(aggregatedMissingIDs, missingID)
	}

	if len(aggregatedMissingIDs) > 0 {
		numan_log.Debug(ctx).Dep(numan_log.DepPostgres).Count(len(aggregatedMissingIDs)).Msg("inbox_l1_cache_miss_fallback_l3")

		fallbackResultsFromPg, errPgFallback := postgres.FuncLoadConversationFallback(ctx, userID, aggregatedMissingIDs)
		if errPgFallback == nil {
			for _, fallbackRecord := range fallbackResultsFromPg {

				convLiteRequest := fallbackRecord.Conversation
				if convLiteRequest.Type == variables.ConversationTypeCommunityPub && convLiteRequest.Mode == "" {
					convLiteRequest.Mode = string(lite_models.ResolveCommunityMode(convLiteRequest))
				}

				memberLiteRequest := lite_models.MemberLiteRequest{
					ConversationID:    fallbackRecord.Member.ConversationID,
					UserID:            userID,
					Role:              fallbackRecord.Member.Role,
					Settings:          fallbackRecord.Member.Settings,
					FrozenMessageID:   fallbackRecord.Member.FrozenMessageID,
					LastReadMessageID: fallbackRecord.Member.LastReadMessageID,
					UnreadCount:       fallbackRecord.Member.UnreadCount,
					JoinedAt:          fallbackRecord.Member.JoinedAt,
				}

				foundMetasMap[fallbackRecord.Conversation.ID] = convLiteRequest
				foundMembersMap[fallbackRecord.Conversation.ID] = memberLiteRequest

				// AUTO-GUÉRISON SYNCHRONE ET ASYNCHRONE L3 -> L1
				go func(meta lite_models.ConvLiteRequest, mem lite_models.MemberLiteRequest) {
					backgroundCtx := numan_log.DetachContext(ctx)
					err := redis.ConvMeta.SetObject(backgroundCtx, meta.ID, meta)
					if err != nil {
						numan_log.Warn(backgroundCtx).Err(err).Dep(numan_log.DepRedis).ConversationID(meta.ID).Msg("conv_meta_l1_rehydration_failed")
					}

					compositeKey := fmt.Sprintf("%d:%d", mem.ConversationID, mem.UserID)
					err = redis.ConvMembers.SetObject(backgroundCtx, compositeKey, mem)
					if err != nil {
						numan_log.Warn(backgroundCtx).Err(err).Dep(numan_log.DepRedis).ConversationID(mem.ConversationID).Msg("conv_member_l1_rehydration_failed")
					}
				}(convLiteRequest, memberLiteRequest)
			}
		} else {
			numan_log.Error(ctx).Err(errPgFallback).Dep(numan_log.DepPostgres).Count(len(aggregatedMissingIDs)).Msg("inbox_l3_fallback_failed")
		}
	}

	// ── ÉTAPE 5 : ASSEMBLAGE FINAL ET TRI DYNAMIQUE ( ÉPINGLES / PINNED ) ───
	var finalInboxItemsList []InboxItemView
	for _, conversationID := range extractedConversationIDs {
		metaPayload, okMeta := foundMetasMap[conversationID]
		memberPayload, okMember := foundMembersMap[conversationID]

		if okMeta && okMember {
			finalInboxItemsList = append(finalInboxItemsList, InboxItemView{
				Conversation: metaPayload,
				Member:       memberPayload,
			})
		}
	}

	// Tri dynamique pour remonter les conversations épinglées (Pinned != -1) en haut de la liste
	sort.Slice(finalInboxItemsList, func(i, j int) bool {
		pinIndexI := finalInboxItemsList[i].Member.Settings.Pinned
		pinIndexJ := finalInboxItemsList[j].Member.Settings.Pinned

		// 1. Les deux sont épinglés (>= 0) -> tri par la valeur de l'index de pin
		if pinIndexI != -1 && pinIndexJ != -1 {
			return pinIndexI < pinIndexJ
		}
		// 2. Uniquement i est épinglé
		if pinIndexI != -1 {
			return true
		}
		// 3. Uniquement j est épinglé
		if pinIndexJ != -1 {
			return false
		}
		// 4. Aucun n'est épinglé (-1) -> tri chronologique inversé (Dernier message reçu en premier)
		return finalInboxItemsList[i].Conversation.LastMessageID > finalInboxItemsList[j].Conversation.LastMessageID
	})

	return finalInboxItemsList, nil
}

// ############################################################################
// # OPÉRATIONS D'ÉCRITURE (DÉLÉGATION DEPUIS LES WORKERS)
// ############################################################################

// ProcessNewMessageInSpeedCache met à jour les métadonnées, les compteurs non-lus
// et le classement Inbox, avec Auto-Guérison L2/L3 -> L1.
func ProcessNewMessageInSpeedCache(ctx context.Context, messageID int64, conversationID int64, senderID int64) ([]int64, error) {
	var notifiedUserIDs []int64

	// 1. AUTO-GUÉRISON DE LA CONVERSATION (CONVMETA)
	var convLiteRequest lite_models.ConvLiteRequest
	errMeta := redis.ConvMeta.GetObject(ctx, conversationID, &convLiteRequest)

	if errMeta != nil || convLiteRequest.ID == 0 {
		// Cache Miss : La conversation a été évincée de la RAM, réhydratation via Mongo (L2)
		mongoConv, errMongo := mongo.MongoGetConversation(ctx, conversationID)
		if errMongo != nil {
			numan_log.Warn(ctx).Err(errMongo).Dep(numan_log.DepMongo).ConversationID(conversationID).Msg("conv_meta_l2_fallback_failed")
		} else if mongoConv.ID != 0 {
			convLiteRequest = service.ToConvLiteRequest(mongoConv)
			convLiteRequest.LastMessageID = messageID
			err := redis.ConvMeta.SetObject(ctx, conversationID, convLiteRequest)
			if err != nil {
				return nil, numan_error.NewAppError(
					http.StatusInternalServerError,
					numan_error.CodeCacheError,
					"Impossible de mettre à jour les métadonnées de la conversation dans le cache.",
					err,
				)
			}
		}
	} else {
		convLiteRequest.LastMessageID = messageID
		err := redis.ConvMeta.SetObject(ctx, conversationID, convLiteRequest)
		if err != nil {
			return nil, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeCacheError,
				"Impossible de mettre à jour les métadonnées de la conversation dans le cache.",
				err,
			)
		}
	}

	// 2. RÉCUPÉRATION ET AUTO-GUÉRISON DES PARTICIPANTS
	participantStringsList, errRedisParts := redis.ConvParticipants.SMembers(ctx, conversationID)

	if errRedisParts != nil || len(participantStringsList) == 0 {
		postgresParticipantIDs, errPg := postgres.FuncGetConversationParticipantIDs(ctx, conversationID)
		if errPg != nil {
			numan_log.Warn(ctx).Err(errPg).Dep(numan_log.DepPostgres).ConversationID(conversationID).Msg("conv_participants_l3_fallback_failed")
		} else if len(postgresParticipantIDs) > 0 {
			membersAny := make([]any, len(postgresParticipantIDs))
			for i, participantID := range postgresParticipantIDs {
				participantStringsList = append(participantStringsList, strconv.FormatInt(participantID, 10))
				membersAny[i] = participantID
			}
			if err := redis.ConvParticipants.SAdd(ctx, conversationID, membersAny...); err != nil { // Réhydrate le SET L1 en 1 seul RTT
				return nil, numan_error.NewAppError(
					http.StatusInternalServerError,
					numan_error.CodeCacheError,
					"Impossible d'ajouter les participants dans le cache de la conversation.",
					err,
				)
			}
		}
	}

	// 3. INCRÉMENTATION DES "UNREAD" ET MISE À JOUR DE L'INBOX (PIPELINÉ : O(1) RTT)
	participantIDs := make([]int64, 0, len(participantStringsList))
	recipientIDs := make([]int64, 0, len(participantStringsList))
	for _, participantString := range participantStringsList {
		pid := pkg.ParseInt64(participantString)
		participantIDs = append(participantIDs, pid)
		if pid != senderID {
			recipientIDs = append(recipientIDs, pid)
		}
	}

	notifiedUserIDs = recipientIDs

	// A. Lecture batchée L1 de tous les ConvMembers destinataires en 1 RTT
	updatedMembers := make([]redis.MemberSpeedCacheWrite, 0, len(recipientIDs))
	if len(recipientIDs) > 0 {
		raws, found, errMGet := redis.ConvMembers.MGetCompositeInt64(ctx, conversationID, recipientIDs)
		if errMGet != nil {
			// Dégradation gracieuse : on tente L3 individuellement si MGET échoue
			raws = nil
			found = nil
		}

		var missingRecipientIDs []int64
		for i, recipientID := range recipientIDs {
			var memberLiteRequest lite_models.MemberLiteRequest
			loadedFromL1 := false
			if found != nil && found[i] {
				if errDec := redis.UnmarshalMsgPackString(raws[i], &memberLiteRequest); errDec == nil && memberLiteRequest.ConversationID != 0 {
					loadedFromL1 = true
				}
			}

			if !loadedFromL1 {
				missingRecipientIDs = append(missingRecipientIDs, recipientID)
				continue
			}

			memberLiteRequest.UnreadCount++
			updatedMembers = append(updatedMembers, redis.MemberSpeedCacheWrite{
				ConversationID: conversationID,
				UserID:         recipientID,
				Data:           memberLiteRequest,
			})
		}

		// Réhydratation batchée L3 (1 seule requête SQL ANY($2) au lieu d'un N+1 de 500 FuncGetMember)
		if len(missingRecipientIDs) > 0 {
			pgMembersByID, errPgBatch := postgres.FuncLoadMembersByIDsBatch(ctx, conversationID, missingRecipientIDs)
			if errPgBatch != nil {
				numan_log.Warn(ctx).Err(errPgBatch).Dep(numan_log.DepPostgres).ConversationID(conversationID).Msg("conv_members_l3_batch_fallback_failed")
			} else {
				for _, recipientID := range missingRecipientIDs {
					pgMemberRecord, ok := pgMembersByID[recipientID]
					if !ok || pgMemberRecord.ID == 0 {
						continue
					}
					memberLiteRequest := lite_models.MemberLiteRequest{
						ConversationID:    pgMemberRecord.ConversationID,
						UserID:            pgMemberRecord.UserID,
						Role:              pgMemberRecord.Role,
						Settings:          service.ToMemberSettingsLite(pgMemberRecord.Settings),
						FrozenMessageID:   pgMemberRecord.FrozenMessageID,
						LastReadMessageID: pgMemberRecord.LastReadMessageID,
						UnreadCount:       pgMemberRecord.UnreadCount + 1,
						JoinedAt:          pgMemberRecord.JoinedAt,
					}
					updatedMembers = append(updatedMembers, redis.MemberSpeedCacheWrite{
						ConversationID: conversationID,
						UserID:         recipientID,
						Data:           memberLiteRequest,
					})
				}
			}
		}
	}

	// B. Écriture batchée L1 en 1 RTT : UserInbox ZAddWithCap + InboxActivity + ConvMembers
	if len(participantIDs) > 0 || len(updatedMembers) > 0 {
		nowMs := domain.NowMillis()
		if errPipe := redis.ExecSpeedCacheNewMessagePipeline(ctx, conversationID, participantIDs, messageID, variables.MaxZsetInbox, nowMs, updatedMembers); errPipe != nil {
			return nil, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeCacheError,
				"Impossible de mettre à jour le cache de messagerie des participants.",
				errPipe,
			)
		}
	}

	return notifiedUserIDs, nil
}

// AddMemberToSpeedCache indexe un nouveau membre dans le cache de messagerie L1.
func AddMemberToSpeedCache(ctx context.Context, memberPayload lite_models.MemberLiteRequest) error {
	return AddMemberToSpeedCacheForType(ctx, memberPayload, variables.ConversationTypeCommunityPub)
}

// AddMemberToSpeedCacheForType indexe un nouveau membre dans le Speed Cache L1 en ne touchant
// SpeedCommunity que si convType == variables.ConversationTypeCommunityPub (évite 1 RTT inutile).
func AddMemberToSpeedCacheForType(ctx context.Context, memberPayload lite_models.MemberLiteRequest, convType int) error {
	if errPipe := redis.ExecAddMemberSpeedCachePipeline(ctx, memberPayload.ConversationID, memberPayload.UserID, memberPayload); errPipe != nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible d'ajouter le membre dans le cache de la conversation.",
			errPipe,
		)
	}

	if convType == variables.ConversationTypeCommunityPub && memberPayload.Role >= 0 {
		updateCommunityMemberCountInSpeedCache(ctx, memberPayload.ConversationID, 1)
	}

	return nil
}

// AddMembersToSpeedCacheForType indexe un lot de nouveaux membres d'une conversation en 1 RTT
// dans ConvParticipants + ConvMembers, et met à jour SpeedCommunity en une seule passe si nécessaire.
func AddMembersToSpeedCacheForType(ctx context.Context, convID int64, convType int, members ...lite_models.MemberLiteRequest) error {
	if len(members) == 0 {
		return nil
	}
	if len(members) == 1 {
		return AddMemberToSpeedCacheForType(ctx, members[0], convType)
	}

	writes := make([]redis.MemberSpeedCacheWrite, len(members))
	activeDelta := 0
	for i := range members {
		writes[i] = redis.MemberSpeedCacheWrite{
			ConversationID: members[i].ConversationID,
			UserID:         members[i].UserID,
			Data:           members[i],
		}
		if members[i].Role >= 0 {
			activeDelta++
		}
	}
	if errPipe := redis.ExecAddMembersSpeedCachePipeline(ctx, convID, writes); errPipe != nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible d'ajouter les membres dans le cache de la conversation.",
			errPipe,
		)
	}
	if convType == variables.ConversationTypeCommunityPub && activeDelta > 0 {
		updateCommunityMemberCountInSpeedCache(ctx, convID, activeDelta)
	}
	return nil
}

// RemoveMemberFromSpeedCache nettoie les index lorsqu'un membre quitte ou est expulsé.
func RemoveMemberFromSpeedCache(ctx context.Context, conversationID int64, userID int64) error {
	_, err := RemoveMemberFromSpeedCacheWithTimestampForType(ctx, conversationID, userID, variables.ConversationTypeCommunityPub)
	return err
}

// RemoveMemberFromSpeedCacheWithTimestampForType nettoie les index L1 en 1 RTT et retourne
// le timestamp InboxActivity écrit (évite un second TouchInboxActivity), tout en ne touchant
// SpeedCommunity que si convType == variables.ConversationTypeCommunityPub.
func RemoveMemberFromSpeedCacheWithTimestampForType(ctx context.Context, conversationID int64, userID int64, convType int) (int64, error) {
	if convType == variables.ConversationTypeCommunityPub {
		var oldMemberPayload lite_models.MemberLiteRequest
		if errGet := redis.ConvMembers.GetObjectCompositeInt64(ctx, conversationID, userID, &oldMemberPayload); errGet == nil && oldMemberPayload.Role >= 0 {
			updateCommunityMemberCountInSpeedCache(ctx, conversationID, -1)
		}
	}

	nowMs := domain.NowMillis()
	if errPipe := redis.ExecRemoveMemberSpeedCachePipeline(ctx, conversationID, userID, nowMs); errPipe != nil {
		return -1, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible de retirer le participant du cache de la conversation.",
			errPipe,
		)
	}

	return nowMs, nil
}

// ResetMemberUnreadCountInSpeedCache remet le compteur à 0 et met à jour le watermark de lecture.
func ResetMemberUnreadCountInSpeedCache(ctx context.Context, conversationID int64, userID int64, lastReadMessageID int64) error {
	var memberLitePayload lite_models.MemberLiteRequest
	compositeMemberKey := fmt.Sprintf("%d:%d", conversationID, userID)

	errGet := redis.ConvMembers.GetObject(ctx, compositeMemberKey, &memberLitePayload)
	if errGet != nil && !numan_error.Is(errGet, redis.ErrNotFound) {
		numan_log.Warn(ctx).Err(errGet).Dep(numan_log.DepRedis).ConversationID(conversationID).Msg("conv_member_unread_reset_read_failed")
	}
	if errGet == nil && memberLitePayload.ConversationID != 0 {
		memberLitePayload.UnreadCount = 0

		if lastReadMessageID > memberLitePayload.LastReadMessageID {
			memberLitePayload.LastReadMessageID = lastReadMessageID
		}

		errSet := redis.ConvMembers.SetObject(ctx, compositeMemberKey, memberLitePayload)
		if errSet != nil {
			return numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeCacheError,
				"Impossible de mettre à jour le membre dans le cache.",
				errSet,
			)
		}

		err := redis.InboxActivity.SetPrimitive(ctx, userID, domain.NowMillis())
		if err != nil {
			return numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeCacheError,
				"Impossible de mettre à jour l'activité de l'inbox dans le cache.",
				err,
			)
		}
	}

	return nil
}

// ############################################################################
// # GESTION DU CYCLE DE VIE ET RÉHYDRATATION
// ############################################################################

// PurgeUserConversations vide le ZSET inbox utilisateur pour forcer un rechargement L2/L3.
func PurgeUserConversations(ctx context.Context, userID int64) error {
	errDel := redis.UserInbox.DeleteObject(ctx, userID)
	if errDel != nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible de purger l'inbox de l'utilisateur dans le cache.",
			errDel,
		)
	}
	return nil
}

// RehydrateConversationItemInSpeedCache réhydrate le cache L1 à partir d'une donnée fraîche L2/L3.
func RehydrateConversationItemInSpeedCache(ctx context.Context, fullConversation conversation_models.ConversationPayload, fullMember member_models.MemberPayload, paginationOffset int64) {
	RehydrateConversationWithMembersInSpeedCache(ctx, fullConversation, paginationOffset, fullMember)
}

// RehydrateConversationWithMembersInSpeedCache réhydrate ConvMeta (1 seule fois) et un lot de membres
// dans le Speed Cache L1 en un seul Pipeline Redis (1 RTT).
func RehydrateConversationWithMembersInSpeedCache(ctx context.Context, fullConversation conversation_models.ConversationPayload, paginationOffset int64, fullMembers ...member_models.MemberPayload) {
	if paginationOffset >= 100 || len(fullMembers) == 0 {
		return
	}

	convLiteRequest := service.ToConvLiteRequest(fullConversation)
	writes := make([]redis.MemberSpeedCacheWrite, len(fullMembers))
	for i := range fullMembers {
		m := fullMembers[i]
		writes[i] = redis.MemberSpeedCacheWrite{
			ConversationID: m.ConversationID,
			UserID:         m.UserID,
			Data: lite_models.MemberLiteRequest{
				ConversationID:    m.ConversationID,
				UserID:            m.UserID,
				Role:              m.Role,
				Settings:          service.ToMemberSettingsLite(m.Settings),
				FrozenMessageID:   m.FrozenMessageID,
				LastReadMessageID: m.LastReadMessageID,
				UnreadCount:       m.UnreadCount,
				JoinedAt:          m.JoinedAt,
			},
		}
	}

	if err := redis.ExecRehydrateConversationPipeline(ctx, convLiteRequest.ID, convLiteRequest, writes, convLiteRequest.LastMessageID, 100); err != nil {
		numan_log.Warn(ctx).Err(err).Dep(numan_log.DepRedis).ConversationID(convLiteRequest.ID).Msg("conv_l1_rehydration_pipeline_failed")
	}
}

// ############################################################################
// # AMORÇAGE (SEEDING) MESSAGERIE
// ############################################################################

// seedMessagingSpeedCache reconstruit l'intégralité du cache Inbox et Conversations depuis Postgres.
func seedMessagingSpeedCache(ctx context.Context) error {
	numan_log.Info(ctx).Msg("speed_cache_messaging_seeding_started")

	activeConversationsList, errPgConv := postgres.FuncLoadActiveConversations(ctx)
	if errPgConv != nil {
		// Error already wrapped by FuncLoadActiveConversations; propagate it without wrapping again.
		return errPgConv
	}

	for _, conversationRecord := range activeConversationsList {
		convLiteRequest := conversationRecord
		if convLiteRequest.Type == variables.ConversationTypeCommunityPub && convLiteRequest.Mode == "" {
			convLiteRequest.Mode = string(lite_models.ResolveCommunityMode(convLiteRequest))
		}
		err := redis.ConvMeta.SetObject(ctx, convLiteRequest.ID, convLiteRequest)
		if err != nil {
			return numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeCacheError,
				"Impossible d'initialiser les métadonnées de conversation dans le cache.",
				err,
			)
		}
	}

	activeMembersList, errPgMem := postgres.FuncLoadActiveMembers(ctx)
	if errPgMem != nil {
		// Error already wrapped by FuncLoadActiveMembers; propagate it without wrapping again.
		return errPgMem
	}

	for _, activeMemberRecord := range activeMembersList {
		compositeMemberKey := fmt.Sprintf("%d:%d", activeMemberRecord.Member.ConversationID, activeMemberRecord.Member.UserID)

		memberLiteRequest := lite_models.MemberLiteRequest{
			ConversationID:    activeMemberRecord.Member.ConversationID,
			UserID:            activeMemberRecord.Member.UserID,
			Role:              activeMemberRecord.Member.Role,
			Settings:          activeMemberRecord.Member.Settings,
			FrozenMessageID:   activeMemberRecord.Member.FrozenMessageID,
			LastReadMessageID: activeMemberRecord.Member.LastReadMessageID,
			UnreadCount:       activeMemberRecord.Member.UnreadCount,
			JoinedAt:          activeMemberRecord.Member.JoinedAt,
		}

		err := redis.ConvMembers.SetObject(ctx, compositeMemberKey, memberLiteRequest)
		if err != nil {
			return numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeCacheError,
				"Impossible d'initialiser le membre dans le cache.",
				err,
			)
		}
		err = redis.ConvParticipants.SAdd(ctx, activeMemberRecord.Member.ConversationID, activeMemberRecord.Member.UserID)
		if err != nil {
			return numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeCacheError,
				"Impossible d'initialiser les participants dans le cache.",
				err,
			)
		}

		if activeMemberRecord.LastMessageID.Valid && activeMemberRecord.LastMessageID.Int64 > 0 {
			err = redis.UserInbox.ZAddWithCap(ctx, activeMemberRecord.Member.UserID, float64(activeMemberRecord.LastMessageID.Int64), activeMemberRecord.Member.ConversationID, 100)
			if err != nil {
				return numan_error.NewAppError(
					http.StatusInternalServerError,
					numan_error.CodeCacheError,
					"Impossible d'initialiser l'inbox de l'utilisateur dans le cache.",
					err,
				)
			}
		}
	}

	numan_log.Info(ctx).Int("conversations", len(activeConversationsList)).Int("members", len(activeMembersList)).Msg("speed_cache_messaging_seeding_completed")
	return nil
}

// GetDirectConversationCache cherche l'existence d'une conversation privée en L1.
func GetDirectConversationCache(ctx context.Context, userOneID int64, userTwoID int64) (int64, error) {
	conversationIDStringsList, errRedis := redis.UserInbox.ZRevRange(ctx, userOneID, 0, -1)
	if errRedis != nil {
		return 0, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible de lire l'inbox depuis le cache.",
			errRedis,
		)
	}
	if len(conversationIDStringsList) == 0 {
		return 0, numan_error.NewNotFound(numan_error.CodeNotFound, "Conversation directe introuvable dans le cache.", nil)
	}

	candidateConversationIDs := pkg.ParseInt64List(conversationIDStringsList)

	metaGetResult, errMetaGet := redis.ConvMeta.GetMany(ctx, candidateConversationIDs)
	if errMetaGet != nil {
		return 0, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible de lire les métadonnées de conversation depuis le cache.",
			errMetaGet,
		)
	}

	userTwoStringID := strconv.FormatInt(userTwoID, 10)

	for _, conversationID := range candidateConversationIDs {
		binaryData, isFound := metaGetResult.Found[conversationID]
		if !isFound {
			continue
		}

		var metaPayload lite_models.ConvLiteRequest
		// Type 0 correspond aux messages privés (DM)
		if errUnmarshal := msgpack.Unmarshal(binaryData, &metaPayload); errUnmarshal == nil && metaPayload.Type == 0 {
			participantStringsList, errParts := redis.ConvParticipants.SMembers(ctx, conversationID)
			if errParts == nil {
				for _, participantString := range participantStringsList {
					if participantString == userTwoStringID {
						return conversationID, nil
					}
				}
			}
		}
	}

	return 0, numan_error.NewNotFound(numan_error.CodeNotFound, "Conversation directe introuvable dans le cache.", nil)
}

// UpdateMemberSpeedCacheKnownActive met à jour le Speed Cache du membre en 1 RTT en évitant
// la lecture préalable ConvMembers lorsque l'état actif antérieur (wasActive) est déjà connu de l'appelant.
func UpdateMemberSpeedCacheKnownActive(ctx context.Context, memberPayload lite_models.MemberLiteRequest, wasActive bool) error {
	isActive := memberPayload.Role >= 0
	if isActive && !wasActive {
		updateCommunityMemberCountInSpeedCache(ctx, memberPayload.ConversationID, 1)
	} else if !isActive && wasActive {
		updateCommunityMemberCountInSpeedCache(ctx, memberPayload.ConversationID, -1)
	}

	nowMs := domain.NowMillis()
	if errPipe := redis.ExecUpdateMemberSpeedCachePipeline(ctx, memberPayload.ConversationID, memberPayload.UserID, memberPayload, isActive, nowMs); errPipe != nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible de mettre à jour le membre dans le cache.",
			errPipe,
		)
	}
	return nil
}

// UpdateMemberSpeedCache écrase l'état complet du membre en RAM (O(1))
// et gère dynamiquement sa présence dans les listes de Fan-Out.
func UpdateMemberSpeedCache(ctx context.Context, memberPayload lite_models.MemberLiteRequest) error {
	_, err := UpdateMemberSpeedCacheWithTimestamp(ctx, memberPayload)
	return err
}

// UpdateMemberSpeedCacheWithTimestamp met à jour le Speed Cache du membre en un seul Pipeline (1 RTT)
// et retourne le timestamp d'activité Inbox écrit (pour éviter un second TouchInboxActivity redondant).
func UpdateMemberSpeedCacheWithTimestamp(ctx context.Context, memberPayload lite_models.MemberLiteRequest) (int64, error) {
	return UpdateMemberSpeedCacheWithTimestampForType(ctx, memberPayload, variables.ConversationTypeCommunityPub, true)
}

// UpdateMemberSpeedCacheWithTimestampForType met à jour le Speed Cache du membre en 1 RTT
// en évitant la lecture préalable ConvMembers + SpeedCommunity lorsque convType != CommunityPub
// ou lorsque checkMemberCount est false (ex: Pin/Unpin qui ne modifie pas le statut actif).
func UpdateMemberSpeedCacheWithTimestampForType(ctx context.Context, memberPayload lite_models.MemberLiteRequest, convType int, checkMemberCount bool) (int64, error) {
	isActive := memberPayload.Role >= 0
	if checkMemberCount && convType == variables.ConversationTypeCommunityPub {
		var oldMemberPayload lite_models.MemberLiteRequest
		wasActive := false
		if errGet := redis.ConvMembers.GetObjectCompositeInt64(ctx, memberPayload.ConversationID, memberPayload.UserID, &oldMemberPayload); errGet == nil && oldMemberPayload.ConversationID != 0 {
			wasActive = oldMemberPayload.Role >= 0
		}

		if isActive && !wasActive {
			updateCommunityMemberCountInSpeedCache(ctx, memberPayload.ConversationID, 1)
		} else if !isActive && wasActive {
			updateCommunityMemberCountInSpeedCache(ctx, memberPayload.ConversationID, -1)
		}
	}

	nowMs := domain.NowMillis()
	if errPipe := redis.ExecUpdateMemberSpeedCachePipeline(ctx, memberPayload.ConversationID, memberPayload.UserID, memberPayload, isActive, nowMs); errPipe != nil {
		return -1, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible de mettre à jour le membre dans le cache.",
			errPipe,
		)
	}

	return nowMs, nil
}

// AddConversationToUserInbox ajoute une conversation dans la boîte de réception d'un utilisateur.
func AddConversationToUserInbox(ctx context.Context, userID int64, conversationID int64, lastMessageID int64) error {
	errZAdd := redis.UserInbox.ZAddWithCap(ctx, userID, float64(lastMessageID), conversationID, 100)
	if errZAdd != nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible d'ajouter la conversation à l'inbox dans le cache.",
			errZAdd,
		)
	}
	return nil
}

// TouchInboxActivity signale une modification dans la boîte de réception de l'utilisateur.
func TouchInboxActivity(ctx context.Context, userID int64) int64 {
	currentTimestampMs := domain.NowMillis()
	err := redis.InboxActivity.SetPrimitive(ctx, userID, currentTimestampMs)
	if err != nil {
		numan_log.Warn(ctx).Err(err).Dep(numan_log.DepRedis).TargetUserID(userID).Msg("inbox_activity_timestamp_update_failed")
		return -1
	}

	return currentTimestampMs
}
