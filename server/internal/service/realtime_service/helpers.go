package realtime_service

import (
	"context"
	"net/http"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// ############################################################################
// # UTILITAIRES : ROUTAGE WEBSOCKET (FAN-OUT VS TWITCH)
// ############################################################################

// BroadcastToConversation est le routeur intelligent qui décide du mode de diffusion
// en fonction du type de conversation (Mode Twitch pour Communautés, Mode Fan-Out pour Groupes).
func BroadcastToConversation(ctx context.Context, conversationID int64, eventType string, eventPayload any) error {

	conversationPayload, errCache := object_cache_service.GetConversationFromObjectCache(ctx, conversationID)
	if errCache != nil {
		// Error already wrapped by object_cache_service.GetConversationFromObjectCache; propagate it without wrapping again.
		return errCache
	}

	return BroadcastToConversationWithTypeAndParticipants(ctx, conversationID, conversationPayload.Type, eventType, eventPayload, nil)
}

// BroadcastToConversationWithTypeAndParticipants évite la relecture de la conversation en L1
// et réutilise éventuellement la liste des participants déjà chargée pour le mode Fan-Out.
func BroadcastToConversationWithTypeAndParticipants(ctx context.Context, conversationID int64, conversationType int, eventType string, eventPayload any, preloadedParticipants []int64) error {
	// ── ROUTAGE : MODE TWITCH (COMMUNAUTÉS PRIVÉES ET PUBLIQUES) ────────────
	if conversationType == variables.ConversationTypeCommunityPriv || conversationType == variables.ConversationTypeCommunityPub {
		// Error already wrapped by DistributeToCommunity; propagate it without wrapping again.
		return DistributeToCommunity(ctx, eventType, eventPayload, conversationID)
	}

	// ── ROUTAGE : MODE FAN-OUT (MESSAGES PRIVÉS ET GROUPES) ─────────────────
	targetUserIDs := preloadedParticipants
	if targetUserIDs == nil {
		// On récupère les membres instantanément en RAM (O(1))
		participantsStringList, errRedis := redis.ConvParticipants.SMembers(ctx, conversationID)
		if errRedis != nil {
			return numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeCacheError, "Échec de la récupération des participants de la conversation", errRedis)
		}
		if len(participantsStringList) == 0 {
			return nil
		}
		targetUserIDs = pkg.ParseInt64List(participantsStringList)
	}
	if len(targetUserIDs) == 0 {
		return nil
	}

	// Error already wrapped by DistributeToUsers; propagate it without wrapping again.
	return DistributeToUsers(ctx, eventType, eventPayload, targetUserIDs)
}
