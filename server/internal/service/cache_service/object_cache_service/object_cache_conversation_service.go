package object_cache_service

import (
	"context"
	"net/http"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/conversation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/member_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
)

// ############################################################################
// # SERVICE : OBJECT CACHE (CONVERSATIONS LFU)
// ############################################################################

// GetConversationFromObjectCache récupère le payload complet d'une conversation depuis le cache LFU.
func GetConversationFromObjectCache(ctx context.Context, conversationID int64) (conversation_models.ConversationPayload, error) {
	var conversationPayload conversation_models.ConversationPayload

	errRedis := redis.Conversations.GetObjectInt64(ctx, conversationID, &conversationPayload)
	if errRedis != nil {
		if numan_error.Is(errRedis, redis.ErrNotFound) {
			return conversation_models.ConversationPayload{}, numan_error.NewNotFound(numan_error.CodeNotFound, "Conversation introuvable dans le cache.", errRedis)
		}
		return conversation_models.ConversationPayload{}, numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeCacheError, "Impossible de récupérer la conversation depuis l'Object Cache.", errRedis)
	}

	return conversationPayload, nil
}

// SetConversationInObjectCache insère ou met à jour une conversation dans le cache LFU.
func SetConversationInObjectCache(ctx context.Context, conversationPayload conversation_models.ConversationPayload) error {
	errRedis := redis.Conversations.SetObject(ctx, conversationPayload.ID, conversationPayload)
	if errRedis != nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible de sauvegarder la conversation dans l'Object Cache.",
			errRedis,
		)
	}
	return nil
}

// GetMemberAndConversationL1 lit en 1 RTT (Pipeline Redis) le membre et la conversation depuis le cache L1.
// Retourne (member, memberOK, conv, convOK) sans déclencher de fallback L2/L3.
func GetMemberAndConversationL1(ctx context.Context, conversationID, userID int64) (
	member_models.MemberPayload,
	bool,
	conversation_models.ConversationPayload,
	bool,
) {
	var member member_models.MemberPayload
	var conv conversation_models.ConversationPayload

	mRaw, mFound, cRaw, cFound, err := redis.BatchGetMemberAndConversation(ctx, conversationID, userID)
	if err != nil {
		return member, false, conv, false
	}

	var memberOK, convOK bool
	if mFound {
		if errUnmarshal := redis.UnmarshalMsgPackString(mRaw, &member); errUnmarshal == nil && member.ID != 0 {
			memberOK = true
		}
	}
	if cFound {
		if errUnmarshal := redis.UnmarshalMsgPackString(cRaw, &conv); errUnmarshal == nil && conv.ID != 0 {
			convOK = true
		}
	}
	return member, memberOK, conv, convOK
}
