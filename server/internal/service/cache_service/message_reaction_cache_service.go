package cache_service

import (
	"context"
	"net/http"
	"strconv"
	"sync"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/message_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
)

// ############################################################################
// # SERVICE : CACHE DES RÉACTIONS DE MESSAGERIE (HASH)
// ############################################################################

// GetUserReaction récupère l'emoji spécifique posé par un utilisateur sur un message.
func GetUserReaction(ctx context.Context, messageID int64, userID int64) (string, error) {
	emojiString, errRedis := redis.MessageUserReactions.HGet(ctx, messageID, strconv.FormatInt(userID, 10))

	if errRedis != nil {
		if numan_error.Is(errRedis, redis.ErrNotFound) {
			return "", nil
		}
		return "", numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible de récupérer la réaction de l'utilisateur depuis le cache.",
			errRedis,
		)
	}

	return emojiString, nil
}

// SetUserReaction sauvegarde en RAM (O(1)) l'emoji choisi par l'utilisateur.
func SetUserReaction(ctx context.Context, messageID int64, userID int64, emojiString string) error {
	errRedis := redis.MessageUserReactions.HSet(ctx, messageID, strconv.FormatInt(userID, 10), emojiString)
	if errRedis != nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible d'enregistrer la réaction dans le cache.",
			errRedis,
		)
	}
	return nil
}

// DeleteUserReaction supprime la trace de la réaction de l'utilisateur.
func DeleteUserReaction(ctx context.Context, messageID int64, userID int64) error {
	errRedis := redis.MessageUserReactions.HDel(ctx, messageID, strconv.FormatInt(userID, 10))
	if errRedis != nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible de supprimer la réaction du cache.",
			errRedis,
		)
	}
	return nil
}

// IncrementReactionCount modifie le compteur aggloméré d'un emoji spécifique.
func IncrementReactionCount(ctx context.Context, messageID int64, emojiString string, delta int64) error {
	newCounterValue, errRedis := redis.MessageReactionCounts.HIncrBy(ctx, messageID, emojiString, delta)
	if errRedis != nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible de modifier le compteur de réactions dans le cache.",
			errRedis,
		)
	}

	// Nettoyage automatique RAM si le compteur tombe à zéro ou en négatif pour ne pas polluer le Payload JSON.
	if newCounterValue <= 0 {
		errDel := redis.MessageReactionCounts.HDel(ctx, messageID, emojiString)
		if errDel != nil {
			numan_log.Warn(ctx).Err(errDel).Dep(numan_log.DepRedis).MessageID(messageID).Str("emoji", emojiString).Msg("message_reaction_count_cleanup_failed")
		}
	}

	return nil
}

// GetMessageReactionCounts récupère l'ensemble des compteurs agglomérés pour un message (O(1)).
func GetMessageReactionCounts(ctx context.Context, messageID int64) (map[string]int, error) {
	rawReactionMap, errRedis := redis.MessageReactionCounts.HGetAll(ctx, messageID)

	if errRedis != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible de récupérer les compteurs de réactions depuis le cache.",
			errRedis,
		)
	}

	reactionCounts := make(map[string]int)
	for emojiKey, countStr := range rawReactionMap {
		parsedCount, errParse := strconv.Atoi(countStr)
		if errParse != nil {
			numan_log.Warn(ctx).Err(errParse).Dep(numan_log.DepRedis).MessageID(messageID).Str("emoji", emojiKey).Msg("message_reaction_count_parse_failed")
			continue
		}
		if parsedCount > 0 {
			reactionCounts[emojiKey] = parsedCount
		}
	}

	return reactionCounts, nil
}

// GetMessagesReactionsBatch récupère en 1 RTT (EVALSHA binaire packé ou Pipeline Redis)
// les compteurs de réactions et la réaction spécifique de callerID pour un lot de messages.
func GetMessagesReactionsBatch(ctx context.Context, messageIDs []int64, callerID int64) ([]map[string]int, []string) {
	n := len(messageIDs)
	if n == 0 {
		return nil, nil
	}
	countsList := make([]map[string]int, n)
	userReacts := make([]string, n)

	usedPacked, errPacked := redis.BatchGetMessageReactionsPacked(
		ctx,
		messageIDs,
		callerID,
		func(msgIdx int, reaction string) {
			userReacts[msgIdx] = reaction
		},
		func(msgIdx int, emoji string, countStr string) {
			parsedCount, errParse := strconv.Atoi(countStr)
			if errParse != nil {
				numan_log.Warn(ctx).Err(errParse).Dep(numan_log.DepRedis).MessageID(messageIDs[msgIdx]).Str("emoji", emoji).Msg("message_reaction_count_parse_failed")
				return
			}
			if parsedCount > 0 {
				m := countsList[msgIdx]
				if m == nil {
					m = make(map[string]int, 2)
					countsList[msgIdx] = m
				}
				m[emoji] = parsedCount
			}
		},
	)
	if errPacked == nil && usedPacked {
		for i := range countsList {
			if countsList[i] == nil {
				countsList[i] = make(map[string]int)
			}
		}
		return countsList, userReacts
	}

	rawPairs, countErrs, uReacts, userErrs, errPipe := redis.BatchGetMessageReactionsFlat(ctx, messageIDs, callerID)
	if errPipe != nil {
		for i, msgID := range messageIDs {
			c, errC := GetMessageReactionCounts(ctx, msgID)
			if errC != nil {
				numan_log.Warn(ctx).Err(errC).Dep(numan_log.DepRedis).MessageID(msgID).Msg("message_reaction_counts_cache_read_failed")
			} else {
				countsList[i] = c
			}
			u, errU := GetUserReaction(ctx, msgID, callerID)
			if errU != nil {
				numan_log.Warn(ctx).Err(errU).Dep(numan_log.DepRedis).MessageID(msgID).Msg("message_user_reaction_cache_read_failed")
			} else {
				userReacts[i] = u
			}
		}
		return countsList, userReacts
	}

	for i, msgID := range messageIDs {
		if countErrs[i] != nil {
			numan_log.Warn(ctx).Err(countErrs[i]).Dep(numan_log.DepRedis).MessageID(msgID).Msg("message_reaction_counts_cache_read_failed")
		} else {
			pairs := rawPairs[i]
			parsedMap := make(map[string]int, len(pairs)/2)
			for j := 0; j+1 < len(pairs); j += 2 {
				emojiKey, countStr := pairs[j], pairs[j+1]
				parsedCount, errParse := strconv.Atoi(countStr)
				if errParse != nil {
					numan_log.Warn(ctx).Err(errParse).Dep(numan_log.DepRedis).MessageID(msgID).Str("emoji", emojiKey).Msg("message_reaction_count_parse_failed")
					continue
				}
				if parsedCount > 0 {
					parsedMap[emojiKey] = parsedCount
				}
			}
			countsList[i] = parsedMap
		}

		if userErrs[i] != nil {
			numan_log.Warn(ctx).Err(userErrs[i]).Dep(numan_log.DepRedis).MessageID(msgID).Msg("message_user_reaction_cache_read_failed")
		} else {
			userReacts[i] = uReacts[i]
		}
	}
	return countsList, userReacts
}

// GetMessagesAndReactionsBatchL1 lit en 1 seul RTT (Pipeline Tier 2 Objects) les payloads L1
// des messages (sans filtrer visibility = false pour les soft deletes) ET leurs réactions/compteurs.
// Sur Cluster, clients séparés, lot unitaire ou repli, exécute les deux lectures en parallèle.
func GetMessagesAndReactionsBatchL1(ctx context.Context, messageIDs []int64, callerID int64) (
	payloads []message_models.MessagePayload,
	found []bool,
	missing []int64,
	countsList []map[string]int,
	userReacts []string,
) {
	n := len(messageIDs)
	if n == 0 {
		return nil, nil, nil, nil, nil
	}

	if n > 1 {
		payloads = make([]message_models.MessagePayload, n)
		found = make([]bool, n)
		countsList = make([]map[string]int, n)
		userReacts = make([]string, n)

		usedFast, errFast := redis.BatchGetMessagesAndReactionsPacked(
			ctx,
			messageIDs,
			callerID,
			func(i int, raw string, hit bool) {
				msgID := messageIDs[i]
				if !hit {
					missing = append(missing, msgID)
					return
				}
				if errDecode := redis.DecodeMessagePayloadFast(raw, &payloads[i]); errDecode != nil {
					numan_log.Warn(ctx).Err(errDecode).Dep(numan_log.DepRedis).MessageID(msgID).Msg("message_l1_batch_unmarshal_failed")
					missing = append(missing, msgID)
					return
				}
				if payloads[i].ID != 0 {
					found[i] = true
				} else {
					missing = append(missing, msgID)
				}
			},
			func(msgIdx int, reaction string) {
				userReacts[msgIdx] = reaction
			},
			func(msgIdx int, emoji string, countStr string) {
				parsedCount, errParse := strconv.Atoi(countStr)
				if errParse != nil {
					numan_log.Warn(ctx).Err(errParse).Dep(numan_log.DepRedis).MessageID(messageIDs[msgIdx]).Str("emoji", emoji).Msg("message_reaction_count_parse_failed")
					return
				}
				if parsedCount > 0 {
					m := countsList[msgIdx]
					if m == nil {
						m = make(map[string]int, 2)
						countsList[msgIdx] = m
					}
					m[emoji] = parsedCount
				}
			},
		)
		if errFast == nil && usedFast {
			for i := range countsList {
				if countsList[i] == nil {
					countsList[i] = make(map[string]int)
				}
			}
			return payloads, found, missing, countsList, userReacts
		}

		// Repli parallèle (Cluster, clients distincts ou FakeRedisServer)
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			payloads, found, missing = object_cache_service.GetMessagesFromObjectCacheBatchAligned(ctx, messageIDs)
		}()
		go func() {
			defer wg.Done()
			countsList, userReacts = GetMessagesReactionsBatch(ctx, messageIDs, callerID)
		}()
		wg.Wait()
		return payloads, found, missing, countsList, userReacts
	}

	payloads, found, missing = object_cache_service.GetMessagesFromObjectCacheBatchAligned(ctx, messageIDs)
	countsList, userReacts = GetMessagesReactionsBatch(ctx, messageIDs, callerID)
	return payloads, found, missing, countsList, userReacts
}
