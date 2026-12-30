package cache_service

import (
	"context"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"sync"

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

var speedCacheMemberSlabPool = sync.Pool{
	New: func() any {
		b := make([]byte, 0, 16*1024)
		return &b
	},
}

// ProcessNewMessageInSpeedCache met à jour les métadonnées, les compteurs non-lus
// et le classement Inbox, avec Auto-Guérison L1 -> L2 Mongo -> L3 Postgres.
func ProcessNewMessageInSpeedCache(ctx context.Context, messageID int64, conversationID int64, senderID int64) ([]int64, error) {
	return processNewMessageInSpeedCacheInternal(ctx, messageID, 1, conversationID, senderID, nil)
}

// ProcessNewMessageInSpeedCacheWithConv évite toute relecture redondante de la conversation (L1/L2/L3)
// lorsque l'appelant dispose déjà de conversationPayload.
func ProcessNewMessageInSpeedCacheWithConv(
	ctx context.Context,
	messageID int64,
	conversationID int64,
	senderID int64,
	preloadedConv *conversation_models.ConversationPayload,
) ([]int64, error) {
	return processNewMessageInSpeedCacheInternal(ctx, messageID, 1, conversationID, senderID, preloadedConv)
}

// ProcessNewMessagesBatchInSpeedCache applique en une seule passe Speed Cache un lot de unreadDelta
// messages consécutifs (dernier ID = lastMessageID) dans une conversation.
func ProcessNewMessagesBatchInSpeedCache(
	ctx context.Context,
	lastMessageID int64,
	unreadDelta int,
	conversationID int64,
	senderID int64,
	preloadedConv *conversation_models.ConversationPayload,
) ([]int64, error) {
	if unreadDelta <= 0 {
		unreadDelta = 1
	}
	return processNewMessageInSpeedCacheInternal(ctx, lastMessageID, unreadDelta, conversationID, senderID, preloadedConv)
}

// UpdatePublicCommunitySystemMessageMetaO1 met à jour en O(1) (sans fan-out UserInbox / UnreadCount /
// ConvMembers / InboxActivity sur les N membres passifs) les métadonnées L1 ConvMeta.LastMessageID
// et le ConvMessageLedger pour un ou plusieurs messages système dans une communauté publique (mode Twitch).
// Le message reste persisté (L1/L2/L3) et diffusé dans le salon via DistributeToCommunity afin de
// préserver une trace publique immédiate sans déclencher de notifications ni saturer Redis en O(N).
func UpdatePublicCommunitySystemMessageMetaO1(
	ctx context.Context,
	conv *conversation_models.ConversationPayload,
	messageIDs []int64,
	nowMs int64,
) error {
	if len(messageIDs) == 0 {
		return nil
	}
	if nowMs <= 0 {
		nowMs = domain.NowMillis()
	}
	lastMessageID := messageIDs[len(messageIDs)-1]
	convID := int64(0)
	if conv != nil && conv.ID != 0 {
		convID = conv.ID
		convLite := service.ToConvLiteRequest(*conv)
		convLite.LastMessageID = lastMessageID
		if errSet := redis.ConvMeta.SetObjectInt64(ctx, conv.ID, convLite); errSet != nil {
			numan_log.Warn(ctx).Err(errSet).Dep(numan_log.DepRedis).ConversationID(conv.ID).Msg("public_community_sysmsg_conv_meta_update_failed")
		}
	}
	if convID > 0 && redis.ConvMessageLedger != nil && redis.ConvMessageLedger.IsReady() {
		score := float64(nowMs)
		for _, mid := range messageIDs {
			if errZ := redis.ConvMessageLedger.ZAdd(ctx, convID, score, strconv.FormatInt(mid, 10)); errZ != nil {
				numan_log.Warn(ctx).Err(errZ).Dep(numan_log.DepRedis).ConversationID(convID).MessageID(mid).Msg("public_community_sysmsg_ledger_write_failed")
			}
		}
	}
	return nil
}

func processNewMessageInSpeedCacheInternal(
	ctx context.Context,
	messageID int64,
	unreadDelta int,
	conversationID int64,
	senderID int64,
	preloadedConv *conversation_models.ConversationPayload,
) ([]int64, error) {
	// 1. MÉTADONNÉES DE LA CONVERSATION (CONVMETA) — encodées pour écriture fusionnée dans le même RTT
	var convMetaRaw []byte
	if preloadedConv != nil && preloadedConv.ID != 0 {
		convLiteRequest := service.ToConvLiteRequest(*preloadedConv)
		convLiteRequest.LastMessageID = messageID
		if raw, errEnc := msgpack.Marshal(convLiteRequest); errEnc == nil {
			convMetaRaw = raw
		}
	} else {
		var convLiteRequest lite_models.ConvLiteRequest
		errMeta := redis.ConvMeta.GetObjectInt64(ctx, conversationID, &convLiteRequest)
		if errMeta != nil || convLiteRequest.ID == 0 {
			// Cache Miss L1 -> L2 Mongo -> L3 Postgres
			mongoConv, errMongo := mongo.MongoGetConversation(ctx, conversationID)
			if errMongo != nil {
				numan_log.Warn(ctx).Err(errMongo).Dep(numan_log.DepMongo).ConversationID(conversationID).Msg("conv_meta_l2_fallback_failed")
			} else if mongoConv.ID != 0 {
				convLiteRequest = service.ToConvLiteRequest(mongoConv)
				convLiteRequest.LastMessageID = messageID
				if raw, errEnc := msgpack.Marshal(convLiteRequest); errEnc == nil {
					convMetaRaw = raw
				}
			}
			if len(convMetaRaw) == 0 {
				if pgConv, errPg := postgres.FuncGetConversation(ctx, conversationID); errPg == nil && pgConv.ID != 0 {
					convLiteRequest = service.ToConvLiteRequest(pgConv)
					convLiteRequest.LastMessageID = messageID
					if raw, errEnc := msgpack.Marshal(convLiteRequest); errEnc == nil {
						convMetaRaw = raw
					}
				}
			}
		} else {
			convLiteRequest.LastMessageID = messageID
			if raw, errEnc := msgpack.Marshal(convLiteRequest); errEnc == nil {
				convMetaRaw = raw
			}
		}
	}

	// Fast-path L1 1 RTT côté serveur (Standalone/Sentinel) : SMEMBERS + ConvMeta + UserInbox + InboxActivity
	// + incrémentation binaire MsgPack en place de unread_count sans transfert TCP des ConvMembers.
	nowMsFast := domain.NowMillis()
	if fastOK, fastRecipients, fastMissing, errFast := redis.ExecSpeedCacheNewMessageL1Fast(
		ctx, conversationID, senderID, unreadDelta, convMetaRaw, messageID, variables.MaxZsetInbox, nowMsFast,
	); errFast != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible de mettre à jour le cache de messagerie des participants.",
			errFast,
		)
	} else if fastOK {
		if len(fastMissing) == 0 {
			return fastRecipients, nil
		}
		// Compléter uniquement les ConvMembers absents en L1 (ConvMeta/UserInbox/InboxActivity déjà écrits).
		slabPtr := speedCacheMemberSlabPool.Get().(*[]byte)
		slab := (*slabPtr)[:0]
		defer func() {
			if cap(slab) <= 1<<20 {
				*slabPtr = slab[:0]
				speedCacheMemberSlabPool.Put(slabPtr)
			}
		}()
		memberUserIDs := make([]int64, 0, len(fastMissing))
		memberEnds := make([]int, 0, len(fastMissing))
		var stillMissing []int64
		mongoMembers, errMongoBatch := mongo.MongoLoadMembersLiteByIDsBatch(ctx, conversationID, fastMissing)
		if errMongoBatch == nil && len(mongoMembers) > 0 {
			foundInMongo := make(map[int64]struct{}, len(mongoMembers))
			for i := range mongoMembers {
				m := &mongoMembers[i]
				m.UnreadCount += unreadDelta
				slab = lite_models.AppendMemberLiteMsgPack(slab, m)
				memberUserIDs = append(memberUserIDs, m.UserID)
				memberEnds = append(memberEnds, len(slab))
				foundInMongo[m.UserID] = struct{}{}
			}
			if len(foundInMongo) < len(fastMissing) {
				stillMissing = make([]int64, 0, len(fastMissing)-len(foundInMongo))
				for _, rid := range fastMissing {
					if _, ok := foundInMongo[rid]; !ok {
						stillMissing = append(stillMissing, rid)
					}
				}
			}
		} else {
			stillMissing = fastMissing
		}
		if len(stillMissing) > 0 {
			pgMembers, errPgBatch := postgres.FuncLoadMembersLiteByIDsBatch(ctx, conversationID, stillMissing)
			if errPgBatch != nil {
				numan_log.Warn(ctx).Err(errPgBatch).Dep(numan_log.DepPostgres).ConversationID(conversationID).Msg("conv_members_l3_batch_fallback_failed")
			} else {
				for i := range pgMembers {
					m := &pgMembers[i]
					m.UnreadCount += unreadDelta
					slab = lite_models.AppendMemberLiteMsgPack(slab, m)
					memberUserIDs = append(memberUserIDs, m.UserID)
					memberEnds = append(memberEnds, len(slab))
				}
			}
		}
		if len(memberUserIDs) > 0 {
			if errPipe := redis.ExecSpeedCacheNewMessageRawBatch(
				ctx, conversationID, nil, false,
				nil, messageID, variables.MaxZsetInbox, nowMsFast,
				memberUserIDs, slab, memberEnds,
			); errPipe != nil {
				return nil, numan_error.NewAppError(
					http.StatusInternalServerError,
					numan_error.CodeCacheError,
					"Impossible de mettre à jour le cache de messagerie des participants.",
					errPipe,
				)
			}
		}
		return fastRecipients, nil
	}

	// Slab MsgPack poolé pour encoder tous les ConvMembers mis à jour sans allocations par membre.
	slabPtr := speedCacheMemberSlabPool.Get().(*[]byte)
	slab := (*slabPtr)[:0]
	defer func() {
		if cap(slab) <= 1<<20 {
			*slabPtr = slab[:0]
			speedCacheMemberSlabPool.Put(slabPtr)
		}
	}()

	var (
		participantIDs        []int64
		recipientIDs          []int64
		rehydrateParticipants bool
		memberUserIDs         []int64
		memberEnds            []int
	)

	// 2. LECTURE PARTICIPANTS L1 (1 seul bulk string sans churn int64->string->int64)
	l1Participants, errRedisParts := redis.GetConvParticipantsInt64(ctx, conversationID)
	if errRedisParts == nil && len(l1Participants) > 0 {
		participantIDs = l1Participants
		recipientIDs = make([]int64, 0, len(participantIDs))
		for _, pid := range participantIDs {
			if pid != senderID {
				recipientIDs = append(recipientIDs, pid)
			}
		}

		if len(recipientIDs) > 0 {
			memberUserIDs = make([]int64, 0, len(recipientIDs))
			memberEnds = make([]int, 0, len(recipientIDs))
			hitFlags := make([]bool, len(recipientIDs))

			errPacked := redis.ConvMembers.MGetCompositeInt64Packed(ctx, conversationID, recipientIDs, func(idx int, raw []byte) {
				var m lite_models.MemberLiteRequest
				if errDec := lite_models.DecodeMemberLiteMsgPack(raw, &m); errDec == nil && m.ConversationID != 0 {
					m.UnreadCount += unreadDelta
					slab = lite_models.AppendMemberLiteMsgPack(slab, &m)
					memberUserIDs = append(memberUserIDs, recipientIDs[idx])
					memberEnds = append(memberEnds, len(slab))
					hitFlags[idx] = true
				}
			})

			var missingRecipientIDs []int64
			if errPacked != nil {
				missingRecipientIDs = recipientIDs
			} else {
				for i, rid := range recipientIDs {
					if !hitFlags[i] {
						missingRecipientIDs = append(missingRecipientIDs, rid)
					}
				}
			}

			// Fallback L2 Mongo puis L3 Postgres uniquement pour les destinataires manquants en L1.
			if len(missingRecipientIDs) > 0 {
				var stillMissing []int64
				mongoMembers, errMongoBatch := mongo.MongoLoadMembersLiteByIDsBatch(ctx, conversationID, missingRecipientIDs)
				if errMongoBatch == nil && len(mongoMembers) > 0 {
					foundInMongo := make(map[int64]struct{}, len(mongoMembers))
					for i := range mongoMembers {
						m := &mongoMembers[i]
						m.UnreadCount += unreadDelta
						slab = lite_models.AppendMemberLiteMsgPack(slab, m)
						memberUserIDs = append(memberUserIDs, m.UserID)
						memberEnds = append(memberEnds, len(slab))
						foundInMongo[m.UserID] = struct{}{}
					}
					if len(foundInMongo) < len(missingRecipientIDs) {
						stillMissing = make([]int64, 0, len(missingRecipientIDs)-len(foundInMongo))
						for _, rid := range missingRecipientIDs {
							if _, ok := foundInMongo[rid]; !ok {
								stillMissing = append(stillMissing, rid)
							}
						}
					}
				} else {
					stillMissing = missingRecipientIDs
				}

				if len(stillMissing) > 0 {
					pgMembers, errPgBatch := postgres.FuncLoadMembersLiteByIDsBatch(ctx, conversationID, stillMissing)
					if errPgBatch != nil {
						numan_log.Warn(ctx).Err(errPgBatch).Dep(numan_log.DepPostgres).ConversationID(conversationID).Msg("conv_members_l3_batch_fallback_failed")
					} else {
						for i := range pgMembers {
							m := &pgMembers[i]
							m.UnreadCount += unreadDelta
							slab = lite_models.AppendMemberLiteMsgPack(slab, m)
							memberUserIDs = append(memberUserIDs, m.UserID)
							memberEnds = append(memberEnds, len(slab))
						}
					}
				}
			}
		}
	} else {
		// Cache Miss L1 ConvParticipants -> L2 MongoDB d'abord, puis L3 PostgreSQL.
		mongoParts, mongoRecipients, errMongoActive := mongo.MongoLoadActiveMembersLiteByConvID(ctx, conversationID, senderID)
		if errMongoActive == nil && len(mongoParts) > 0 {
			participantIDs = mongoParts
			rehydrateParticipants = true
			recipientIDs = make([]int64, 0, len(mongoRecipients))
			memberUserIDs = make([]int64, 0, len(mongoRecipients))
			memberEnds = make([]int, 0, len(mongoRecipients))
			for i := range mongoRecipients {
				m := &mongoRecipients[i]
				recipientIDs = append(recipientIDs, m.UserID)
				m.UnreadCount += unreadDelta
				slab = lite_models.AppendMemberLiteMsgPack(slab, m)
				memberUserIDs = append(memberUserIDs, m.UserID)
				memberEnds = append(memberEnds, len(slab))
			}
		} else {
			postgresParticipantIDs, errPg := postgres.FuncGetConversationParticipantIDs(ctx, conversationID)
			if errPg != nil {
				numan_log.Warn(ctx).Err(errPg).Dep(numan_log.DepPostgres).ConversationID(conversationID).Msg("conv_participants_l3_fallback_failed")
			} else if len(postgresParticipantIDs) > 0 {
				participantIDs = postgresParticipantIDs
				rehydrateParticipants = true
				recipientIDs = make([]int64, 0, len(participantIDs))
				for _, pid := range participantIDs {
					if pid != senderID {
						recipientIDs = append(recipientIDs, pid)
					}
				}
				if len(recipientIDs) > 0 {
					pgMembers, errPgBatch := postgres.FuncLoadMembersLiteByIDsBatch(ctx, conversationID, recipientIDs)
					if errPgBatch != nil {
						numan_log.Warn(ctx).Err(errPgBatch).Dep(numan_log.DepPostgres).ConversationID(conversationID).Msg("conv_members_l3_batch_fallback_failed")
					} else {
						memberUserIDs = make([]int64, 0, len(pgMembers))
						memberEnds = make([]int, 0, len(pgMembers))
						for i := range pgMembers {
							m := &pgMembers[i]
							m.UnreadCount += unreadDelta
							slab = lite_models.AppendMemberLiteMsgPack(slab, m)
							memberUserIDs = append(memberUserIDs, m.UserID)
							memberEnds = append(memberEnds, len(slab))
						}
					}
				}
			}
		}
	}

	// 3. ÉCRITURE BATCHÉE L1 EN 1 RTT (EVALSHA Standalone/Sentinel ou Pipeline Cluster) :
	//    ConvMeta + ConvParticipants (si réhydraté) + UserInbox ZAddWithCap + InboxActivity + ConvMembers
	if len(convMetaRaw) > 0 || len(participantIDs) > 0 || len(memberUserIDs) > 0 {
		nowMs := domain.NowMillis()
		if errPipe := redis.ExecSpeedCacheNewMessageRawBatch(
			ctx, conversationID, convMetaRaw, rehydrateParticipants,
			participantIDs, messageID, variables.MaxZsetInbox, nowMs,
			memberUserIDs, slab, memberEnds,
		); errPipe != nil {
			return nil, numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeCacheError,
				"Impossible de mettre à jour le cache de messagerie des participants.",
				errPipe,
			)
		}
	}

	return recipientIDs, nil
}

// IndexNewConversationInSpeedCache indexe en 1 RTT L1 une nouvelle conversation (ConvMeta + ConvParticipants
// + ConvMembers + UserInbox si lastMessageID > 0 + InboxActivity).
func IndexNewConversationInSpeedCache(
	ctx context.Context,
	conv conversation_models.ConversationPayload,
	members []lite_models.MemberLiteRequest,
	callerID int64,
) (int64, error) {
	convLite := service.ToConvLiteRequest(conv)
	writes := make([]redis.MemberSpeedCacheWrite, len(members))
	for i := range members {
		writes[i] = redis.MemberSpeedCacheWrite{
			ConversationID: members[i].ConversationID,
			UserID:         members[i].UserID,
			Role:           members[i].Role,
			Data:           members[i],
		}
	}
	nowMs := domain.NowMillis()
	if err := redis.ExecIndexNewConversationPipeline(ctx, conv.ID, convLite, writes, conv.LastMessageID, variables.MaxZsetInbox, callerID, nowMs); err != nil {
		return -1, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible d'indexer la nouvelle conversation dans le cache.",
			err,
		)
	}
	return nowMs, nil
}

// MemberMutationWriteOpts décrit la mise à jour L1 + Write-Behind d'une mutation de membre
// regroupée en 1 RTT CoreClient (et ObjectClient si même instance Redis).
type MemberMutationWriteOpts struct {
	MemberPayload             member_models.MemberPayload
	MemberLite                lite_models.MemberLiteRequest
	UpdateParticipants        bool
	Active                    bool
	SpeedCommunityDelta       int // +1 ou -1 si le statut actif a changé
	RemovePublicComm          bool
	AddPublicComm             bool
	InboxActivityUserID       int64
	TargetInboxActivityUserID int64
	Enqueue                   *redis.EnqueueItem
	WorkerQueueKey            string
	WorkerQueuePayload        []byte
	WriteObjectMember         bool
}

// MemberMutationWriteResult regroupe le timestamp InboxActivity et les résultats d'exécution.
type MemberMutationWriteResult struct {
	NowMs             int64
	WroteObjectMember bool
	EnqueueErr        error
	SpeedCacheErr     error
	PublicCommErr     error
	InboxActivityErr  error
	ObjectMemberErr   error
}

// ApplyMemberMutationCoreCacheAndEnqueue exécute en 1 RTT CoreClient la mise à jour Speed Cache du membre,
// l'index communautaire, InboxActivity, la mise en file Write-Behind EnqueueDB et (si même client)
// l'Object Cache Members, puis applique le delta SpeedCommunity uniquement si la communauté est en L1.
func ApplyMemberMutationCoreCacheAndEnqueue(ctx context.Context, opts MemberMutationWriteOpts) (MemberMutationWriteResult, error) {
	var stackBuf [256]byte
	memberLiteRaw := lite_models.AppendMemberLiteMsgPack(stackBuf[:0], &opts.MemberLite)

	var objData any
	if opts.WriteObjectMember {
		objData = opts.MemberPayload
	}

	pipeRes, err := redis.ExecMemberUpdateAndEnqueuePipeline(ctx, redis.MemberUpdateAndEnqueueOpts{
		ConversationID:            opts.MemberLite.ConversationID,
		UserID:                    opts.MemberLite.UserID,
		MemberLiteRaw:             memberLiteRaw,
		UpdateParticipants:        opts.UpdateParticipants,
		Active:                    opts.Active,
		InboxActivityUserID:       opts.InboxActivityUserID,
		TargetInboxActivityUserID: opts.TargetInboxActivityUserID,
		RemovePublicComm:          opts.RemovePublicComm,
		AddPublicComm:             opts.AddPublicComm,
		FetchSpeedCommunity:       opts.SpeedCommunityDelta != 0,
		Enqueue:                   opts.Enqueue,
		WorkerQueueKey:            opts.WorkerQueueKey,
		WorkerQueuePayload:        opts.WorkerQueuePayload,
		ObjectMemberData:          objData,
	})
	if err != nil {
		return MemberMutationWriteResult{NowMs: pipeRes.NowMs, EnqueueErr: pipeRes.EnqueueErr}, err
	}

	if opts.SpeedCommunityDelta != 0 && pipeRes.SpeedCommFound && len(pipeRes.SpeedCommRaw) > 0 {
		var commLite lite_models.CommunityLiteRequest
		if errUn := redis.UnmarshalMsgPackString(pipeRes.SpeedCommRaw, &commLite); errUn == nil && commLite.ID != 0 {
			commLite.MemberCount += opts.SpeedCommunityDelta
			if commLite.MemberCount < 0 {
				commLite.MemberCount = 0
			}
			if errSet := redis.SpeedCommunity.SetObjectInt64(ctx, commLite.ID, commLite); errSet != nil {
				numan_log.Warn(ctx).Err(errSet).Dep(numan_log.DepRedis).ConversationID(opts.MemberLite.ConversationID).Msg("speed_community_member_count_update_failed")
			}
		}
	}

	return MemberMutationWriteResult{
		NowMs:             pipeRes.NowMs,
		WroteObjectMember: pipeRes.WroteObjectMember,
		EnqueueErr:        pipeRes.EnqueueErr,
		SpeedCacheErr:     pipeRes.SpeedCacheErr,
		PublicCommErr:     pipeRes.PublicCommErr,
		InboxActivityErr:  pipeRes.InboxActivityErr,
		ObjectMemberErr:   pipeRes.ObjectMemberErr,
	}, nil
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
			Role:           members[i].Role,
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
			Role:           m.Role,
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
		if activeMemberRecord.Member.Role >= 0 {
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
	}

	if redis.SystemReadiness != nil && redis.SystemReadiness.IsReady() {
		if errReady := redis.SystemReadiness.SetPrimitive(ctx, "conv_participants", "1"); errReady != nil {
			numan_log.Warn(ctx).Err(errReady).Dep(numan_log.DepRedis).Msg("conv_participants_readiness_mark_failed")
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
