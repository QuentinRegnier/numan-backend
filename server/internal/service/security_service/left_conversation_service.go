package security_service

import (
	"context"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/conversation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/member_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/mongo"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// ############################################################################
// # SERVICE DE SÉCURITÉ : DROITS D'ADMINISTRATION DE CONVERSATION
// ############################################################################

// LeftConversation vérifie les droits d'administration de l'utilisateur sur une conversation
// et retourne la conversation hydratée avec un mécanisme de cascade L1 -> L2 -> L3.
func LeftConversation(ctx context.Context, conversationID int64, userID int64) (conversation_models.ConversationPayload, error) {
	var conversationPayload conversation_models.ConversationPayload
	var memberPayload member_models.MemberPayload
	var isConversationFound, isMemberFound bool

	// ── ÉTAPE 1 : TENTATIVE L1 (OBJECT CACHE - LFU) ─────────────────────────

	if cachedConversation, err := object_cache_service.GetConversationFromObjectCache(ctx, conversationID); err == nil && cachedConversation.ID != 0 {
		conversationPayload = cachedConversation
		isConversationFound = true
	}

	if cachedMember, err := object_cache_service.GetMemberFromObjectCache(ctx, conversationID, userID); err == nil && cachedMember.ID != 0 {
		memberPayload = cachedMember
		isMemberFound = true
	}

	// ── ÉTAPE 2 : CASCADE L2 (MONGODB WARM STORAGE) ─────────────────────────

	if !isConversationFound {
		if mongoConversation, err := mongo.MongoGetConversation(ctx, conversationID); err == nil && mongoConversation.ID != 0 {
			conversationPayload = mongoConversation
			isConversationFound = true
			if errSet := object_cache_service.SetConversationInObjectCache(ctx, conversationPayload); errSet != nil {
				numan_log.Warn(ctx).Err(errSet).Dep(numan_log.DepRedis).ConversationID(conversationPayload.ID).Action(numan_log.ActionHydrate).Msg("left_conversation_l1_heal_from_l2_failed")
			}
		}
	}

	if !isMemberFound {
		if mongoMember, err := mongo.MongoGetMember(ctx, conversationID, userID); err == nil && mongoMember.ID != 0 {
			memberPayload = mongoMember
			isMemberFound = true
			if errSet := object_cache_service.SetMemberInObjectCache(ctx, memberPayload); errSet != nil {
				numan_log.Warn(ctx).Err(errSet).Dep(numan_log.DepRedis).ConversationID(conversationID).Action(numan_log.ActionHydrate).Msg("left_conversation_member_l1_heal_from_l2_failed")
			}
		}
	}

	// ── ÉTAPE 3 : CASCADE ABSOLUE L3 (POSTGRESQL COLD STORAGE) ──────────────

	if !isConversationFound {
		pgConversation, errPg := postgres.FuncGetConversation(ctx, conversationID)
		if errPg != nil {
			// Error already wrapped by FuncGetConversation; propagate it without wrapping again.
			return conversation_models.ConversationPayload{}, errPg
		}

		if pgConversation.ID != 0 {
			conversationPayload = pgConversation
			isConversationFound = true

			// AUTO-GUÉRISON L1 (Immédiat en RAM)
			if errSet := object_cache_service.SetConversationInObjectCache(ctx, conversationPayload); errSet != nil {
				numan_log.Warn(ctx).Err(errSet).Dep(numan_log.DepRedis).ConversationID(conversationPayload.ID).Action(numan_log.ActionHydrate).Msg("left_conversation_l1_heal_from_l3_failed")
			}

			// AUTO-GUÉRISON L2 (Asynchrone via Worker Mongo)
			go func(conv conversation_models.ConversationPayload) {
				backgroundCtx := numan_log.DetachContext(ctx)
				if errQueue := redis.EnqueueDB(backgroundCtx, conv.ID, conv.ID, redis.EntityConversation, redis.ActionUpdate, conv, redis.TargetMongo); errQueue != nil {
					numan_log.Warn(backgroundCtx).Err(errQueue).Dep(numan_log.DepRedis).ConversationID(conv.ID).Action(numan_log.ActionHydrate).Msg("left_conversation_l2_heal_enqueue_failed")
				}
			}(conversationPayload)
		}
	}

	if !isMemberFound {
		pgMember, errPg := postgres.FuncGetMember(ctx, conversationID, userID)
		if errPg != nil {
			// Error already wrapped by FuncGetMember; propagate it without wrapping again.
			return conversation_models.ConversationPayload{}, errPg
		}

		if pgMember.ID != 0 {
			memberPayload = pgMember
			isMemberFound = true

			// AUTO-GUÉRISON L1 (Immédiat en RAM)
			if errSet := object_cache_service.SetMemberInObjectCache(ctx, memberPayload); errSet != nil {
				numan_log.Warn(ctx).Err(errSet).Dep(numan_log.DepRedis).ConversationID(conversationID).Action(numan_log.ActionHydrate).Msg("left_conversation_member_l1_heal_from_l3_failed")
			}

			// AUTO-GUÉRISON L2 (Asynchrone via Worker Mongo)
			go func(mem member_models.MemberPayload) {
				backgroundCtx := numan_log.DetachContext(ctx)
				// PartitionKey = ConversationID pour grouper les requêtes membres d'une même conversation
				if errQueue := redis.EnqueueDB(backgroundCtx, mem.ID, mem.ConversationID, redis.EntityMembers, redis.ActionUpdate, mem, redis.TargetMongo); errQueue != nil {
					numan_log.Warn(backgroundCtx).Err(errQueue).Dep(numan_log.DepRedis).ConversationID(mem.ConversationID).Action(numan_log.ActionHydrate).Msg("left_conversation_member_l2_heal_enqueue_failed")
				}
			}(memberPayload)
		}
	}

	// ── ÉTAPE 4 : VÉRIFICATION DES RÈGLES MÉTIER ET DE SÉCURITÉ ─────────────

	if !isConversationFound || conversationPayload.State == variables.ConversationStateArchived {
		return conversation_models.ConversationPayload{}, numan_error.NewNotFound(numan_error.CodeNotFound, "Conversation introuvable ou archivée.", nil)
	}

	if !isMemberFound || memberPayload.Role < variables.MemberRoleNormal {
		return conversation_models.ConversationPayload{}, numan_error.NewForbidden(numan_error.CodeForbidden, "Accès refusé : vous ne faites pas ou plus partie de cette conversation.", nil)
	}

	// Le rôle doit être au moins Admin (1) ou Propriétaire (2) pour satisfaire ce middleware
	if memberPayload.Role < variables.MemberRoleAdmin {
		return conversation_models.ConversationPayload{}, numan_error.NewForbidden(numan_error.CodeForbidden, "Accès refusé : droits d'administration requis pour cette opération.", nil)
	}

	return conversationPayload, nil
}
