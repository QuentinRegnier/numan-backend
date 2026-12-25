package conversation_service

import (
	"context"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/conversation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/mongo"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/security_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// ############################################################################
// # SERVICE : ÉPINGLER / DÉPINDLER UNE CONVERSATION
// ############################################################################

// TogglePinConversation épingle une conversation au sommet de la boîte de réception
// en attribuant un "slot" d'index (0, 1 ou 2) avec un plafond à 3. L'action est idempotente.
func TogglePinConversation(ctx context.Context, callerID int64, input conversation_models.PinConversationInput) (conversation_models.PinConversationOutput, error) {
	if callerID <= 0 {
		return conversation_models.PinConversationOutput{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'identifiant utilisateur est invalide.", nil)
	}
	if err := input.Validate(); err != nil {
		// Error already wrapped by input.Validate; propagate it without wrapping again.
		return conversation_models.PinConversationOutput{}, err
	}

	// ── ÉTAPE 1 : CONTRÔLE D'ACCÈS ZERO-TRUST ────────────────────────────────
	memberPayload, errSecurity := security_service.LeftMember(ctx, input.ConversationID, callerID)
	if errSecurity != nil {
		// Error already wrapped by security_service.LeftMember; propagate it without wrapping again.
		return conversation_models.PinConversationOutput{}, errSecurity
	}

	// Idempotence : si la conversation est déjà épinglée, on retourne un succès silencieux
	if memberPayload.Settings.Pinned >= 0 {
		return conversation_models.PinConversationOutput{}, nil
	}

	// ── ÉTAPE 2 : CALCUL DES SLOTS DISPONIBLES (CASCADE L2 -> L3) ───────────
	var pinnedIndices []int

	pinnedIndices, errMongo := mongo.MongoGetPinnedIndices(callerID)
	if errMongo != nil || len(pinnedIndices) == 0 {
		var errPg error
		pinnedIndices, errPg = postgres.FuncGetPinnedIndices(ctx, callerID)
		if errPg != nil {
			// Error already wrapped by postgres.FuncGetPinnedIndices; propagate it without wrapping again.
			return conversation_models.PinConversationOutput{}, errPg
		}
	}

	// Règle métier stricte : 3 épingles maximum
	if len(pinnedIndices) >= variables.MaxPinConversation {
		return conversation_models.PinConversationOutput{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Vous ne pouvez épingler que 3 conversations au maximum.", nil)
	}

	// Détermination du slot vide (0, 1 ou 2) sans allocation heap pour les cas usuels (<= 8)
	maxPin := variables.MaxPinConversation
	var usedSlotsStack [8]bool
	var usedSlots []bool
	if maxPin <= len(usedSlotsStack) {
		usedSlots = usedSlotsStack[:maxPin]
	} else {
		usedSlots = make([]bool, maxPin)
	}
	for _, indexValue := range pinnedIndices {
		if indexValue >= 0 && indexValue < maxPin {
			usedSlots[indexValue] = true
		}
	}

	availableSlotIndex := -1
	for slotIterator := 0; slotIterator < maxPin; slotIterator++ {
		if !usedSlots[slotIterator] {
			availableSlotIndex = slotIterator
			break
		}
	}

	memberPayload.Settings.Pinned = availableSlotIndex
	memberPayload.UpdatedAt = domain.NowMillis()

	// ── ÉTAPE 3 : MISE À JOUR SYNCHRONE L1 (OBJECT ET SPEED CACHE) ──────────
	if errSetMem := object_cache_service.SetMemberInObjectCache(ctx, memberPayload); errSetMem != nil {
		numan_log.Warn(ctx).Err(errSetMem).Dep(numan_log.DepRedis).ConversationID(input.ConversationID).Msg("conversation_pin_member_object_cache_update_failed")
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
		numan_log.Warn(ctx).Err(errSpeed).Dep(numan_log.DepRedis).ConversationID(input.ConversationID).Msg("conversation_pin_member_speed_cache_update_failed")
	}

	// ── ÉTAPE 4 : PERSISTANCE ASYNCHRONE ────────────────────────────────────
	errQueue := redis.EnqueueDB(ctx, memberPayload.ID, input.ConversationID, redis.EntityMembers, redis.ActionUpdate, memberPayload, redis.TargetAll)
	if errQueue != nil {
		// Error already wrapped by redis.EnqueueDB; propagate it without wrapping again.
		return conversation_models.PinConversationOutput{}, errQueue
	}

	// ── ÉTAPE 5 : MARQUAGE D'ACTIVITÉ (DIRTY FLAG) ──────────────────────────
	// UpdateMemberSpeedCacheWithTimestamp a déjà mis à jour InboxActivity en pipeline si errSpeed == nil.
	if errSpeed != nil || latestActivityTimestampMs <= 0 {
		latestActivityTimestampMs = cache_service.TouchInboxActivity(ctx, callerID)
	}

	return conversation_models.PinConversationOutput{
		InboxUpdateAt: latestActivityTimestampMs,
	}, nil
}
