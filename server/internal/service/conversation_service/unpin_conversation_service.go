package conversation_service

import (
	"context"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/conversation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/security_service"
)

// ############################################################################
// # SERVICE : RETRAIT D'ÉPINGLE (UNPIN) D'UNE CONVERSATION
// ############################################################################

// UnpinConversation gère le retrait d'une épingle sur une conversation.
// Libère le "slot" (0, 1 ou 2) pour de futures épingles. Action idempotente.
func UnpinConversation(ctx context.Context, callerID int64, input conversation_models.UnpinConversationInput) (conversation_models.UnpinConversationOutput, error) {
	if callerID <= 0 {
		return conversation_models.UnpinConversationOutput{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'identifiant utilisateur est invalide.", nil)
	}
	if err := input.Validate(); err != nil {
		// Error already wrapped by input.Validate; propagate it without wrapping again.
		return conversation_models.UnpinConversationOutput{}, err
	}

	// ── ÉTAPE 1 : CONTRÔLE D'ACCÈS (CASCADE L1->L2->L3) ─────────────────────

	memberPayload, errSecurity := security_service.LeftMember(ctx, input.ConversationID, callerID)
	if errSecurity != nil {
		// Error already wrapped by security_service.LeftMember; propagate it without wrapping again.
		return conversation_models.UnpinConversationOutput{}, errSecurity
	}

	// ── ÉTAPE 2 : IDEMPOTENCE (VÉRIFICATION D'ÉTAT) ─────────────────────────

	if memberPayload.Settings.Pinned == -1 {
		return conversation_models.UnpinConversationOutput{}, nil // Déjà retirée, on sort proprement
	}

	// ── ÉTAPE 3 : APPLICATION DU RETRAIT ────────────────────────────────────

	memberPayload.Settings.Pinned = -1
	memberPayload.UpdatedAt = domain.NowMillis()

	// ── ÉTAPE 4 : MISE À JOUR SYNCHRONE EN RAM L1 ───────────────────────────

	if errSetMem := object_cache_service.SetMemberInObjectCache(ctx, memberPayload); errSetMem != nil {
		numan_log.Warn(ctx).Err(errSetMem).Dep(numan_log.DepRedis).ConversationID(input.ConversationID).Msg("conversation_unpin_member_object_cache_update_failed")
	}

	memberLiteRequest := lite_models.MemberLiteRequest{
		ConversationID:    memberPayload.ConversationID,
		UserID:            memberPayload.UserID,
		Role:              memberPayload.Role,
		Settings:          service.ToMemberSettingsLite(memberPayload.Settings),
		UnreadCount:       memberPayload.UnreadCount,
		FrozenMessageID:   memberPayload.FrozenMessageID,
		LastReadMessageID: memberPayload.LastReadMessageID,
		JoinedAt:          memberPayload.JoinedAt,
	}
	latestActivityTimestampMs, errSpeed := cache_service.UpdateMemberSpeedCacheWithTimestampForType(ctx, memberLiteRequest, 0, false)
	if errSpeed != nil {
		numan_log.Warn(ctx).Err(errSpeed).Dep(numan_log.DepRedis).ConversationID(input.ConversationID).Msg("conversation_unpin_member_speed_cache_update_failed")
	}

	// ── ÉTAPE 5 : PERSISTANCE ASYNCHRONE (WRITE-BEHIND) ─────────────────────

	// La clé de partition est l'ID de la conversation pour conserver l'ordre des requêtes
	errQueue := redis.EnqueueDB(ctx, memberPayload.ID, input.ConversationID, redis.EntityMembers, redis.ActionUpdate, memberPayload, redis.TargetAll)
	if errQueue != nil {
		// Error already wrapped by redis.EnqueueDB; propagate it without wrapping again.
		return conversation_models.UnpinConversationOutput{}, errQueue
	}

	// ── ÉTAPE 6 : MARQUAGE D'ACTIVITÉ (DIRTY FLAG) ──────────────────────────
	// UpdateMemberSpeedCacheWithTimestamp a déjà mis à jour InboxActivity en pipeline si errSpeed == nil.
	if errSpeed != nil || latestActivityTimestampMs <= 0 {
		latestActivityTimestampMs = cache_service.TouchInboxActivity(ctx, callerID)
	}

	return conversation_models.UnpinConversationOutput{
		InboxUpdateAt: latestActivityTimestampMs,
	}, nil
}
