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

// GetMembersAndConversationsBatchL1 lit en 1 RTT (MGET/Pipeline sur Tier 2 ObjectClient) un lot
// de couples (Member(convID, callerID), Conversation(convID)) depuis le cache L1.
// Retourne des slices alignées 1:1 avec convIDs sans déclencher de fallback L2/L3.
func GetMembersAndConversationsBatchL1(ctx context.Context, convIDs []int64, callerID int64) (
	members []member_models.MemberPayload,
	memberOK []bool,
	convs []conversation_models.ConversationPayload,
	convOK []bool,
) {
	n := len(convIDs)
	if n == 0 {
		return nil, nil, nil, nil
	}
	members = make([]member_models.MemberPayload, n)
	memberOK = make([]bool, n)
	convs = make([]conversation_models.ConversationPayload, n)
	convOK = make([]bool, n)

	mRaws, mFound, cRaws, cFound, err := redis.BatchGetMembersAndConversationsL1(ctx, convIDs, callerID)
	if err != nil {
		return members, memberOK, convs, convOK
	}

	for i := 0; i < n; i++ {
		if mFound[i] {
			if errUn := redis.UnmarshalMsgPackString(mRaws[i], &members[i]); errUn == nil && members[i].ID != 0 {
				memberOK[i] = true
			}
		}
		if cFound[i] {
			if errUn := redis.UnmarshalMsgPackString(cRaws[i], &convs[i]); errUn == nil && convs[i].ID != 0 {
				convOK[i] = true
			}
		}
	}
	return members, memberOK, convs, convOK
}

// SetMemberAndConversationL1 écrit en 1 RTT (Pipeline Tier 2 ObjectClient) une conversation et un membre dans le cache L1.
func SetMemberAndConversationL1(ctx context.Context, conv conversation_models.ConversationPayload, member member_models.MemberPayload) error {
	return SetConversationsAndMembersInObjectCache(ctx, []conversation_models.ConversationPayload{conv}, []member_models.MemberPayload{member})
}

// SetConversationsAndMembersInObjectCache écrit en 1 RTT (Pipeline Tier 2 ObjectClient) un lot de conversations
// et un lot de membres dans l'Object Cache L1.
func SetConversationsAndMembersInObjectCache(ctx context.Context, convs []conversation_models.ConversationPayload, members []member_models.MemberPayload) error {
	if len(convs) == 0 && len(members) == 0 {
		return nil
	}
	convWrites := make([]redis.ConversationObjectWrite, len(convs))
	for i := range convs {
		convWrites[i] = redis.ConversationObjectWrite{
			ConversationID: convs[i].ID,
			Data:           convs[i],
		}
	}
	memberWrites := make([]redis.MemberSpeedCacheWrite, len(members))
	for i := range members {
		memberWrites[i] = redis.MemberSpeedCacheWrite{
			ConversationID: members[i].ConversationID,
			UserID:         members[i].UserID,
			Data:           members[i],
		}
	}
	if err := redis.ExecSetConversationsAndMembersObjectPipeline(ctx, convWrites, memberWrites); err != nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible de sauvegarder les conversations et membres dans l'Object Cache.",
			err,
		)
	}
	return nil
}
