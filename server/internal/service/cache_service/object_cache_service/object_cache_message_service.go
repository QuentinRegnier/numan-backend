package object_cache_service

import (
	"bytes"
	"context"
	"net/http"
	"strconv"
	"sync"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/conversation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/member_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/message_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/mongo"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/vmihailenco/msgpack/v5"
)

// SyncMessagesInitL1 regroupe les résultats L1 d'initialisation de SyncMessages en 1 RTT.
type SyncMessagesInitL1 struct {
	Member             member_models.MemberPayload
	MemberOK           bool
	Conversation       conversation_models.ConversationPayload
	ConvOK             bool
	ConvErr            error
	ModifiedMessageIDs []int64
	LedgerEntries      []redis.SyncLedgerEntry
	HasMore            bool
	LedgerErr          error
}

// GetSyncMessagesInitPaginatedL1 lit en 1 RTT le membre L1, les métadonnées conversation L1
// et une page déterministe de messages mutés (curseur composé ts+id, défaut 50, max 100) (NL-11).
func GetSyncMessagesInitPaginatedL1(
	ctx context.Context,
	conversationID, callerID, sinceMs, cursorTsMs, cursorMsgID int64,
	hasCursor bool,
	limit int,
) SyncMessagesInitL1 {
	raw := redis.BatchGetSyncMessagesInitPaginated(ctx, conversationID, callerID, sinceMs, cursorTsMs, cursorMsgID, hasCursor, limit)
	ids := make([]int64, len(raw.Entries))
	for i, e := range raw.Entries {
		ids[i] = e.MessageID
	}
	out := SyncMessagesInitL1{
		ConvErr:            raw.ConvErr,
		ModifiedMessageIDs: ids,
		LedgerEntries:      raw.Entries,
		HasMore:            raw.HasMore,
		LedgerErr:          raw.LedgerErr,
	}
	if raw.MemberFound {
		if errUn := redis.UnmarshalMsgPackString(raw.MemberRaw, &out.Member); errUn == nil && out.Member.ID != 0 {
			out.MemberOK = true
		}
	}
	if raw.ConvFound {
		if errUn := redis.UnmarshalMsgPackString(raw.ConvRaw, &out.Conversation); errUn == nil && out.Conversation.ID != 0 {
			out.ConvOK = true
			out.ConvErr = nil
		} else if errUn != nil {
			out.ConvErr = errUn
		}
	}
	return out
}

// GetSyncMessagesInitL1 lit en 1 RTT (Pipeline ou parallèle multi-tier) le membre L1,
// les métadonnées de conversation L1 et les IDs de messages mutés depuis sinceMs.
func GetSyncMessagesInitL1(ctx context.Context, conversationID, callerID, sinceMs int64) SyncMessagesInitL1 {
	var stack [24]byte
	stack[0] = '('
	minScore := string(strconv.AppendInt(stack[:1], sinceMs, 10))

	raw := redis.BatchGetSyncMessagesInit(ctx, conversationID, callerID, minScore, "+inf", 1000)
	out := SyncMessagesInitL1{
		ConvErr:            raw.ConvErr,
		ModifiedMessageIDs: raw.ModifiedMessageIDs,
		LedgerErr:          raw.LedgerErr,
	}

	if raw.MemberFound {
		if errUn := redis.UnmarshalMsgPackString(raw.MemberRaw, &out.Member); errUn == nil && out.Member.ID != 0 {
			out.MemberOK = true
		}
	}
	if raw.ConvFound {
		if errUn := redis.UnmarshalMsgPackString(raw.ConvRaw, &out.Conversation); errUn == nil && out.Conversation.ID != 0 {
			out.ConvOK = true
			out.ConvErr = nil
		} else if errUn != nil {
			out.ConvErr = errUn
		}
	}

	return out
}

var messageBatchBufPool = sync.Pool{
	New: func() any {
		return bytes.NewBuffer(make([]byte, 0, 4096))
	},
}

// ############################################################################
// # SERVICE : OBJECT CACHE (MESSAGES LFU & PIPELINE D'HYDRATATION)
// ############################################################################

// GetMessagesFromObjectCacheBatchAligned lit un lot de messages depuis l'Object Cache L1 en 1 seul RTT
// SANS filtrer visibility = false (préserve les soft deletes) et SANS allocation de map.
// Retourne des slices alignées 1:1 avec `messageIDs` (payloads, found) et la liste des IDs manquants.
func GetMessagesFromObjectCacheBatchAligned(ctx context.Context, messageIDs []int64) ([]message_models.MessagePayload, []bool, []int64) {
	n := len(messageIDs)
	if n == 0 {
		return nil, nil, nil
	}
	payloads := make([]message_models.MessagePayload, n)
	found := make([]bool, n)
	var missing []int64

	errMGet := redis.Messages.MGetInt64Packed(ctx, messageIDs, func(i int, raw string, hit bool) {
		messageID := messageIDs[i]
		if !hit {
			missing = append(missing, messageID)
			return
		}
		if errDecode := redis.DecodeMessagePayloadFast(raw, &payloads[i]); errDecode != nil {
			numan_log.Warn(ctx).Err(errDecode).Dep(numan_log.DepRedis).MessageID(messageID).Msg("message_l1_batch_unmarshal_failed")
			missing = append(missing, messageID)
			return
		}
		if payloads[i].ID != 0 {
			found[i] = true
		} else {
			missing = append(missing, messageID)
		}
	})
	if errMGet != nil {
		numan_log.Warn(ctx).Err(errMGet).Dep(numan_log.DepRedis).Msg("messages_l1_batch_mget_failed")
		return payloads, found, messageIDs
	}

	return payloads, found, missing
}

// GetMessagesFromObjectCacheBatch lit un lot de messages depuis l'Object Cache L1 en 1 seul RTT (MGET)
// SANS filtrer visibility = false (contrairement à GetMessagesView), afin de préserver les soft deletes
// nécessaires à la synchronisation delta client.
func GetMessagesFromObjectCacheBatch(ctx context.Context, messageIDs []int64) (map[int64]message_models.MessagePayload, []int64) {
	resolved := make(map[int64]message_models.MessagePayload, len(messageIDs))
	if len(messageIDs) == 0 {
		return resolved, nil
	}

	raws, found, errMGet := redis.Messages.MGetInt64Strings(ctx, messageIDs)
	if errMGet != nil {
		numan_log.Warn(ctx).Err(errMGet).Dep(numan_log.DepRedis).Msg("messages_l1_batch_mget_failed")
		return resolved, messageIDs
	}

	var missing []int64
	for i, messageID := range messageIDs {
		if !found[i] {
			missing = append(missing, messageID)
			continue
		}
		var msg message_models.MessagePayload
		if errDecode := redis.UnmarshalMsgPackString(raws[i], &msg); errDecode != nil {
			numan_log.Warn(ctx).Err(errDecode).Dep(numan_log.DepRedis).MessageID(messageID).Msg("message_l1_batch_unmarshal_failed")
			missing = append(missing, messageID)
			continue
		}
		if msg.ID != 0 {
			resolved[msg.ID] = msg
		} else {
			missing = append(missing, messageID)
		}
	}
	return resolved, missing
}

// GetMessageFromObjectCache récupère le payload complet d'un message depuis le cache LFU.
func GetMessageFromObjectCache(ctx context.Context, messageID int64) (message_models.MessagePayload, error) {
	var messagePayload message_models.MessagePayload

	errRedis := redis.Messages.GetObjectInt64(ctx, messageID, &messagePayload)
	if errRedis != nil {
		if numan_error.Is(errRedis, redis.ErrNotFound) {
			return message_models.MessagePayload{}, numan_error.NewNotFound(numan_error.CodeNotFound, "Message introuvable dans le cache.", errRedis)
		}
		return message_models.MessagePayload{}, numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeCacheError, "Impossible de récupérer le message depuis l'Object Cache.", errRedis)
	}

	return messagePayload, nil
}

// SetMessageInObjectCache insère ou met à jour un message dans le cache LFU.
func SetMessageInObjectCache(ctx context.Context, messagePayload message_models.MessagePayload) error {
	errRedis := redis.Messages.SetObject(ctx, messagePayload.ID, messagePayload)
	if errRedis != nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible d'enregistrer le message dans l'Object Cache.",
			errRedis,
		)
	}
	return nil
}

// SetMessagesInObjectCacheBatch insère ou met à jour un lot de messages dans le cache LFU en 1 RTT (pipeline SetManyRaw)
// avec encodage MsgPack dans un buffer poolé unique pour limiter les allocations.
func SetMessagesInObjectCacheBatch(ctx context.Context, messages []message_models.MessagePayload) error {
	if len(messages) == 0 {
		return nil
	}
	if len(messages) == 1 {
		return SetMessageInObjectCache(ctx, messages[0])
	}

	buf := messageBatchBufPool.Get().(*bytes.Buffer)
	buf.Reset()
	defer func() {
		if buf.Cap() <= 1<<20 {
			messageBatchBufPool.Put(buf)
		}
	}()

	enc := msgpack.GetEncoder()
	enc.Reset(buf)
	type span struct {
		id    int64
		start int
		end   int
	}
	spans := make([]span, 0, len(messages))
	for i := range messages {
		if messages[i].ID <= 0 {
			continue
		}
		start := buf.Len()
		if err := enc.Encode(&messages[i]); err != nil {
			msgpack.PutEncoder(enc)
			return numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeCacheError,
				"Impossible d'encoder les messages en lot pour l'Object Cache.",
				err,
			)
		}
		spans = append(spans, span{id: messages[i].ID, start: start, end: buf.Len()})
	}
	msgpack.PutEncoder(enc)
	if len(spans) == 0 {
		return nil
	}
	allBytes := buf.Bytes()
	items := make([]redis.EncodedInt64Item, len(spans))
	for i, sp := range spans {
		items[i] = redis.EncodedInt64Item{ID: sp.id, Data: allBytes[sp.start:sp.end]}
	}
	if errRedis := redis.Messages.SetManyRaw(ctx, items); errRedis != nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible d'enregistrer les messages en lot dans l'Object Cache.",
			errRedis,
		)
	}
	return nil
}

// DeleteMessageFromObjectCache supprime un message du cache LFU.
func DeleteMessageFromObjectCache(ctx context.Context, messageID int64) error {
	errRedis := redis.Messages.DeleteObject(ctx, messageID)
	if errRedis != nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible de supprimer le message de l'Object Cache.",
			errRedis,
		)
	}
	return nil
}

// GetMessagesView est le Pipeline d'Hydratation Optimisé pour les Messages (L1 -> L2 -> L3).
func GetMessagesView(ctx context.Context, targetMessageIDs []int64) ([]message_models.MessagePayload, error) {
	if len(targetMessageIDs) == 0 {
		return []message_models.MessagePayload{}, nil
	}

	finalHydratedMessagesList := make([]message_models.MessagePayload, 0, len(targetMessageIDs))

	// ── ÉTAPE 1 : NIVEAU 1 (REDIS MGET ULTRA-RAPIDE SANS ALLOCATION DE MAP) ─
	raws, found, errMGet := redis.Messages.MGetInt64Strings(ctx, targetMessageIDs)
	var missingIDs []int64
	var temporaryMessagesMap map[int64]message_models.MessagePayload

	if errMGet != nil {
		numan_log.Warn(ctx).Err(errMGet).Dep(numan_log.DepRedis).Msg("messages_l1_mget_failed")
		missingIDs = targetMessageIDs
		temporaryMessagesMap = make(map[int64]message_models.MessagePayload, len(targetMessageIDs))
	} else {
		// Fast-path 100% L1 Hit : on décode directement dans finalHydratedMessagesList sans allouer de map.
		allHit := true
		for i, targetID := range targetMessageIDs {
			if !found[i] {
				allHit = false
				continue
			}
			var msg message_models.MessagePayload
			if errDecode := redis.DecodeMessagePayloadFast(raws[i], &msg); errDecode != nil {
				numan_log.Warn(ctx).Err(errDecode).Dep(numan_log.DepRedis).MessageID(targetID).Msg("message_l1_unmarshal_failed")
				found[i] = false
				allHit = false
				continue
			}
			if allHit && msg.Visibility {
				finalHydratedMessagesList = append(finalHydratedMessagesList, msg)
			} else if !allHit {
				if temporaryMessagesMap == nil {
					temporaryMessagesMap = make(map[int64]message_models.MessagePayload, len(targetMessageIDs))
					for _, prev := range finalHydratedMessagesList {
						temporaryMessagesMap[prev.ID] = prev
					}
					finalHydratedMessagesList = finalHydratedMessagesList[:0]
				}
				temporaryMessagesMap[targetID] = msg
			}
		}

		if allHit {
			return finalHydratedMessagesList, nil
		}

		if temporaryMessagesMap == nil {
			temporaryMessagesMap = make(map[int64]message_models.MessagePayload, len(targetMessageIDs))
			for _, prev := range finalHydratedMessagesList {
				temporaryMessagesMap[prev.ID] = prev
			}
			finalHydratedMessagesList = finalHydratedMessagesList[:0]
		}
		for i, targetID := range targetMessageIDs {
			if !found[i] {
				missingIDs = append(missingIDs, targetID)
			}
		}
	}

	// ── ÉTAPE 2 : NIVEAU 2 (MONGO FALLBACK WARM STORAGE) ───────────────────
	var stillMissingMessageIDs []int64
	if len(missingIDs) > 0 {
		mongoMessagesList, errMongo := mongo.MongoLoadMessagesByIDs(ctx, missingIDs)
		if errMongo == nil {
			mongoFoundMap := make(map[int64]bool, len(mongoMessagesList))
			for _, mongoMessage := range mongoMessagesList {
				temporaryMessagesMap[mongoMessage.ID] = mongoMessage
				mongoFoundMap[mongoMessage.ID] = true
			}
			// PROMOTION L2 -> L1 groupée en 1 seule goroutine + 1 pipeline Redis
			if len(mongoMessagesList) > 0 {
				go func(msgs []message_models.MessagePayload) {
					backgroundCtx := numan_log.DetachContext(ctx)
					if err := SetMessagesInObjectCacheBatch(backgroundCtx, msgs); err != nil {
						numan_log.Warn(backgroundCtx).Err(err).Dep(numan_log.DepRedis).Count(len(msgs)).Action(numan_log.ActionHydrate).Msg("messages_l1_rehydration_from_l2_failed")
					}
				}(mongoMessagesList)
			}

			for _, missingID := range missingIDs {
				if !mongoFoundMap[missingID] {
					stillMissingMessageIDs = append(stillMissingMessageIDs, missingID)
				}
			}
		} else {
			numan_log.Warn(ctx).Err(errMongo).Dep(numan_log.DepMongo).Count(len(missingIDs)).Msg("messages_l2_fallback_failed")
			stillMissingMessageIDs = missingIDs
		}
	}

	// ── ÉTAPE 3 : NIVEAU 3 (POSTGRESQL FALLBACK COLD STORAGE) ──────────────
	if len(stillMissingMessageIDs) > 0 {
		postgresMessagesList, errPg := postgres.FuncLoadMessagesByIDs(ctx, stillMissingMessageIDs)
		if errPg == nil {
			for _, pgMessage := range postgresMessagesList {
				temporaryMessagesMap[pgMessage.ID] = pgMessage
			}
			// PROMOTION L3 -> L2 & L1 groupée en 1 seule goroutine + 2 pipelines Redis
			if len(postgresMessagesList) > 0 {
				go func(msgs []message_models.MessagePayload) {
					backgroundCtx := numan_log.DetachContext(ctx)
					if err := SetMessagesInObjectCacheBatch(backgroundCtx, msgs); err != nil {
						numan_log.Warn(backgroundCtx).Err(err).Dep(numan_log.DepRedis).Count(len(msgs)).Action(numan_log.ActionHydrate).Msg("messages_l1_rehydration_from_l3_failed")
					}
					l2Items := make([]redis.EnqueueItem, len(msgs))
					for i, m := range msgs {
						l2Items[i] = redis.EnqueueItem{
							ID:           m.ID,
							PartitionKey: m.ConversationID,
							Entity:       redis.EntityMessage,
							Action:       redis.ActionUpdate,
							Data:         m,
							Target:       redis.TargetMongo,
						}
					}
					if err := redis.EnqueueDBBatch(backgroundCtx, l2Items); err != nil {
						numan_log.Error(backgroundCtx).Err(err).Dep(numan_log.DepRedis).Count(len(l2Items)).Action(numan_log.ActionSync).Msg("messages_l2_enqueue_failed")
					}
				}(postgresMessagesList)
			}
		} else {
			numan_log.Error(ctx).Err(errPg).Dep(numan_log.DepPostgres).Count(len(stillMissingMessageIDs)).Msg("messages_l3_fallback_failed")
		}
	}

	// ── ÉTAPE 4 : ASSEMBLAGE FINAL STRICT ──────────────────────────────────
	for _, targetID := range targetMessageIDs {
		if messagePayload, isExists := temporaryMessagesMap[targetID]; isExists && messagePayload.Visibility {
			finalHydratedMessagesList = append(finalHydratedMessagesList, messagePayload)
		}
	}

	return finalHydratedMessagesList, nil
}
