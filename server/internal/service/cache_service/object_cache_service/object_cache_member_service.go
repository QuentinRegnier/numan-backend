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
// # SERVICE : OBJECT CACHE (MEMBRES LFU)
// ############################################################################

// GetMemberFromObjectCache récupère le payload complet d'un membre depuis le cache LFU.
func GetMemberFromObjectCache(ctx context.Context, conversationID int64, userID int64) (member_models.MemberPayload, error) {
	var memberPayload member_models.MemberPayload

	errRedis := redis.Members.GetObjectCompositeInt64(ctx, conversationID, userID, &memberPayload)
	if errRedis != nil {
		if numan_error.Is(errRedis, redis.ErrNotFound) {
			return member_models.MemberPayload{}, numan_error.NewNotFound(numan_error.CodeNotFound, "Membre introuvable dans le cache.", errRedis)
		}
		return member_models.MemberPayload{}, numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeCacheError, "Impossible de récupérer le membre depuis l'Object Cache.", errRedis)
	}

	return memberPayload, nil
}

// GetMembersFromObjectCacheBatch récupère un lot de membres depuis le cache LFU en 1 RTT (MGET / Pipeline).
func GetMembersFromObjectCacheBatch(ctx context.Context, conversationID int64, userIDs []int64) ([]member_models.MemberPayload, []bool, error) {
	if len(userIDs) == 0 {
		return nil, nil, nil
	}
	if len(userIDs) == 1 {
		m, err := GetMemberFromObjectCache(ctx, conversationID, userIDs[0])
		if err != nil {
			if numan_error.Is(err, redis.ErrNotFound) || (func() bool {
				appErr, ok := numan_error.AsAppError(err)
				return ok && appErr.HTTPStatus == http.StatusNotFound
			})() {
				return []member_models.MemberPayload{{}}, []bool{false}, nil
			}
			return nil, nil, err
		}
		return []member_models.MemberPayload{m}, []bool{true}, nil
	}
	raws, found, err := redis.Members.MGetCompositeInt64(ctx, conversationID, userIDs)
	if err != nil {
		return nil, nil, numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeCacheError, "Impossible de récupérer les membres depuis l'Object Cache.", err)
	}
	members := make([]member_models.MemberPayload, len(userIDs))
	for i := range userIDs {
		if !found[i] {
			continue
		}
		if errUnmarshal := redis.UnmarshalMsgPackString(raws[i], &members[i]); errUnmarshal != nil {
			found[i] = false
		}
	}
	return members, found, nil
}

// SetMemberInObjectCache insère ou met à jour un membre dans le cache LFU.
func SetMemberInObjectCache(ctx context.Context, memberPayload member_models.MemberPayload) error {
	errRedis := redis.Members.SetObjectCompositeInt64(ctx, memberPayload.ConversationID, memberPayload.UserID, memberPayload)
	if errRedis != nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible de sauvegarder le membre dans l'Object Cache.",
			errRedis,
		)
	}

	return nil
}

// SetConversationAndMembersInObjectCache écrit en un seul Pipeline ObjectClient (1 RTT)
// une conversation et un lot de membres dans le cache LFU.
func SetConversationAndMembersInObjectCache(ctx context.Context, conv conversation_models.ConversationPayload, members ...member_models.MemberPayload) error {
	writes := make([]redis.MemberSpeedCacheWrite, len(members))
	for i := range members {
		writes[i] = redis.MemberSpeedCacheWrite{
			ConversationID: members[i].ConversationID,
			UserID:         members[i].UserID,
			Data:           members[i],
		}
	}
	if err := redis.ExecSetConversationAndMembersObjectPipeline(ctx, conv.ID, conv, writes); err != nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible de sauvegarder la conversation et ses membres dans l'Object Cache.",
			err,
		)
	}
	return nil
}

// SetMembersInObjectCache écrit un lot de membres dans l'Object Cache LFU en 1 RTT (Pipeline ObjectClient).
func SetMembersInObjectCache(ctx context.Context, members ...member_models.MemberPayload) error {
	if len(members) == 0 {
		return nil
	}
	if len(members) == 1 {
		return SetMemberInObjectCache(ctx, members[0])
	}
	writes := make([]redis.MemberSpeedCacheWrite, len(members))
	for i := range members {
		writes[i] = redis.MemberSpeedCacheWrite{
			ConversationID: members[i].ConversationID,
			UserID:         members[i].UserID,
			Data:           members[i],
		}
	}
	if err := redis.ExecSetConversationAndMembersObjectPipeline(ctx, 0, nil, writes); err != nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible de sauvegarder les membres dans l'Object Cache.",
			err,
		)
	}
	return nil
}
