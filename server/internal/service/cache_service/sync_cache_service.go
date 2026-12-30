package cache_service

import (
	"context"
	"net/http"
	"strconv"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
)

// ############################################################################
// # SERVICE : ÉCRITURES DANS LE LEDGER DE SYNCHRONISATION (TRIGGERS)
// ############################################################################

// RecordConversationMutation enregistre une modification globale sur la conversation
// dans le Ledger de CHAQUE participant en un seul aller-retour réseau (O(1) Pipeline Redis).
// Utilisé pour les changements de nom, avatars, permissions, mute, kick...
func RecordConversationMutation(ctx context.Context, conversationID int64, participantIDsList []int64) error {

	currentTimestampMs := float64(domain.NowMillis())
	conversationIDString := strconv.FormatInt(conversationID, 10)

	// DÉLÉGATION DDD ABSOLUE : Le Cache Service ne parle qu'à l'abstraction Collection
	errRedis := redis.UserSyncLedger.ZAddMultiple(ctx, participantIDsList, currentTimestampMs, conversationIDString)
	if errRedis != nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Échec de la mutation du Ledger Conversation",
			errRedis,
		)
	}

	return nil
}

// RecordConversationMutationForConversation enregistre la mutation d'une conversation pour tous ses
// participants stockés dans ConvParticipants (plus d'éventuels extraUserIDs, ex. membre sortant).
// Exécuté côté serveur via EVALSHA Lua en Standalone/Sentinel (0 transfert SMEMBERS) avec repli Cluster-safe.
func RecordConversationMutationForConversation(ctx context.Context, conversationID int64, extraUserIDs ...int64) error {
	currentTimestampMs := float64(domain.NowMillis())
	conversationIDString := strconv.FormatInt(conversationID, 10)

	if errRedis := redis.RecordConversationSyncLedgerForParticipants(ctx, conversationID, currentTimestampMs, conversationIDString, extraUserIDs...); errRedis != nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Échec de la mutation du Ledger Conversation",
			errRedis,
		)
	}
	return nil
}

// RecordMessageMutation enregistre une modification granulaire sur un message
// (Édition, Suppression, Réaction) ET signale la conversation entière comme mutée aux participants.
func RecordMessageMutation(ctx context.Context, conversationID int64, messageID int64, participantIDsList []int64) error {

	currentTimestampMs := float64(domain.NowMillis())
	messageIDString := strconv.FormatInt(messageID, 10)

	// 1. Inscription du message dans le Ledger (ZSET unique par conversation)
	errRedis := redis.ConvMessageLedger.ZAdd(ctx, conversationID, currentTimestampMs, messageIDString)
	if errRedis == nil {
		if errTTL := redis.ConvMessageLedger.RefreshTTL(ctx, conversationID); errTTL != nil {
			numan_log.Warn(ctx).Err(errTTL).Dep(numan_log.DepRedis).ConversationID(conversationID).Msg("conv_message_ledger_ttl_refresh_failed")
		}
	} else {
		numan_log.Warn(ctx).Err(errRedis).Dep(numan_log.DepRedis).ConversationID(conversationID).MessageID(messageID).Msg("conv_message_ledger_write_failed")
	}

	// 2. On "allume le gyrophare" sur la conversation parente pour tous les participants
	if err := RecordConversationMutation(ctx, conversationID, participantIDsList); err != nil {
		// Error already wrapped by RecordConversationMutation; propagate it without wrapping again.
		return err
	}
	return nil
}

// ############################################################################
// # SERVICE : LECTURES DEPUIS LE LEDGER (PULL SYNCHRONIZATION)
// ############################################################################

// formatExclusiveMinScore formate "(" + sinceTimestampMs via un buffer stack sans fmt.Sprintf.
func formatExclusiveMinScore(sinceTimestampMs int64) string {
	var stack [24]byte
	stack[0] = '('
	return string(strconv.AppendInt(stack[:1], sinceTimestampMs, 10))
}

// GetModifiedConversationIDs retourne la liste des IDs de conversations ayant muté depuis un timestamp.
func GetModifiedConversationIDs(ctx context.Context, userID int64, sinceTimestampMs int64) ([]int64, error) {

	// Syntaxe Redis : "(" indique "strictement supérieur"
	minScoreThreshold := formatExclusiveMinScore(sinceTimestampMs)
	maxScoreThreshold := "+inf"

	// DÉLÉGATION DDD : O(log N) abstrait et sécurisé (limite arbitraire fixée à 1000 pour protéger la RAM)
	idStringsList, errRedis := redis.UserSyncLedger.ZRangeByScoreInt64(ctx, userID, minScoreThreshold, maxScoreThreshold, 1000)

	if errRedis != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Erreur lors de la lecture du UserSyncLedger",
			errRedis,
		)
	}

	parsedConversationIDs := pkg.ParseInt64List(idStringsList)

	return parsedConversationIDs, nil
}

// GetModifiedMessageIDs retourne la liste des IDs de messages ayant muté dans une conversation spécifique.
func GetModifiedMessageIDs(ctx context.Context, conversationID int64, sinceTimestampMs int64) ([]int64, error) {

	minScoreThreshold := formatExclusiveMinScore(sinceTimestampMs)
	maxScoreThreshold := "+inf"

	// DÉLÉGATION DDD
	idStringsList, errRedis := redis.ConvMessageLedger.ZRangeByScoreInt64(ctx, conversationID, minScoreThreshold, maxScoreThreshold, 1000)

	if errRedis != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Erreur lors de la lecture du ConvMessageLedger",
			errRedis,
		)
	}

	parsedMessageIDs := pkg.ParseInt64List(idStringsList)

	return parsedMessageIDs, nil
}
