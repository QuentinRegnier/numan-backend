package security_service

import (
	"context"
	"sync"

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
	// ── ÉTAPE 1 : TENTATIVE L1 EN 1 RTT (OBJECT CACHE PIPELINE) ─────────────

	memberPayload, isMemberFound, conversationPayload, isConversationFound := object_cache_service.GetMemberAndConversationL1(ctx, conversationID, userID)

	// ── ÉTAPE 2 : CASCADE L2 (MONGODB WARM STORAGE — PARALLÉLISÉE) ──────────

	var healConvFromL2, healMemberFromL2 bool
	if !isConversationFound && !isMemberFound {
		var mongoConv conversation_models.ConversationPayload
		var mongoMember member_models.MemberPayload
		var errConv, errMember error

		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			mongoMember, errMember = mongo.MongoGetMember(ctx, conversationID, userID)
		}()
		mongoConv, errConv = mongo.MongoGetConversation(ctx, conversationID)
		wg.Wait()

		if errConv == nil && mongoConv.ID != 0 {
			conversationPayload = mongoConv
			isConversationFound = true
			healConvFromL2 = true
		}
		if errMember == nil && mongoMember.ID != 0 {
			memberPayload = mongoMember
			isMemberFound = true
			healMemberFromL2 = true
		}
	} else if !isConversationFound {
		if mongoConversation, err := mongo.MongoGetConversation(ctx, conversationID); err == nil && mongoConversation.ID != 0 {
			conversationPayload = mongoConversation
			isConversationFound = true
			healConvFromL2 = true
		}
	} else if !isMemberFound {
		if mongoMember, err := mongo.MongoGetMember(ctx, conversationID, userID); err == nil && mongoMember.ID != 0 {
			memberPayload = mongoMember
			isMemberFound = true
			healMemberFromL2 = true
		}
	}

	if healConvFromL2 || healMemberFromL2 {
		memberErr, convErr := redis.BatchSetMemberAndConversation(ctx, memberPayload, conversationID, userID, healMemberFromL2, conversationPayload, healConvFromL2)
		if healConvFromL2 && convErr != nil {
			numan_log.Warn(ctx).Err(convErr).Dep(numan_log.DepRedis).ConversationID(conversationPayload.ID).Action(numan_log.ActionHydrate).Msg("left_conversation_l1_heal_from_l2_failed")
		}
		if healMemberFromL2 && memberErr != nil {
			numan_log.Warn(ctx).Err(memberErr).Dep(numan_log.DepRedis).ConversationID(conversationID).Action(numan_log.ActionHydrate).Msg("left_conversation_member_l1_heal_from_l2_failed")
		}
	}

	// ── ÉTAPE 3 : CASCADE ABSOLUE L3 (POSTGRESQL COLD STORAGE — PARALLÉLISÉE) ─

	var healConvFromL3, healMemberFromL3 bool
	if !isConversationFound && !isMemberFound {
		var pgConv conversation_models.ConversationPayload
		var pgMember member_models.MemberPayload
		var errPgConv, errPgMember error

		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			pgMember, errPgMember = postgres.FuncGetMember(ctx, conversationID, userID)
		}()
		pgConv, errPgConv = postgres.FuncGetConversation(ctx, conversationID)
		wg.Wait()

		if errPgConv != nil {
			// Error already wrapped by FuncGetConversation; propagate it without wrapping again.
			return conversation_models.ConversationPayload{}, errPgConv
		}
		if pgConv.ID != 0 {
			conversationPayload = pgConv
			isConversationFound = true
			healConvFromL3 = true
		}
		if errPgMember != nil {
			if healConvFromL3 {
				healLeftConversationFromL3(ctx, conversationID, userID, conversationPayload, true, member_models.MemberPayload{}, false)
			}
			// Error already wrapped by FuncGetMember; propagate it without wrapping again.
			return conversation_models.ConversationPayload{}, errPgMember
		}
		if pgMember.ID != 0 {
			memberPayload = pgMember
			isMemberFound = true
			healMemberFromL3 = true
		}
	} else if !isConversationFound {
		pgConversation, errPg := postgres.FuncGetConversation(ctx, conversationID)
		if errPg != nil {
			// Error already wrapped by FuncGetConversation; propagate it without wrapping again.
			return conversation_models.ConversationPayload{}, errPg
		}
		if pgConversation.ID != 0 {
			conversationPayload = pgConversation
			isConversationFound = true
			healConvFromL3 = true
		}
	} else if !isMemberFound {
		pgMember, errPg := postgres.FuncGetMember(ctx, conversationID, userID)
		if errPg != nil {
			// Error already wrapped by FuncGetMember; propagate it without wrapping again.
			return conversation_models.ConversationPayload{}, errPg
		}
		if pgMember.ID != 0 {
			memberPayload = pgMember
			isMemberFound = true
			healMemberFromL3 = true
		}
	}

	if healConvFromL3 || healMemberFromL3 {
		healLeftConversationFromL3(ctx, conversationID, userID, conversationPayload, healConvFromL3, memberPayload, healMemberFromL3)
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

func healLeftConversationFromL3(
	ctx context.Context,
	conversationID int64,
	userID int64,
	conv conversation_models.ConversationPayload,
	healConv bool,
	mem member_models.MemberPayload,
	healMem bool,
) {
	// AUTO-GUÉRISON L1 en 1 RTT (Pipeline)
	memberErr, convErr := redis.BatchSetMemberAndConversation(ctx, mem, conversationID, userID, healMem, conv, healConv)
	if healConv && convErr != nil {
		numan_log.Warn(ctx).Err(convErr).Dep(numan_log.DepRedis).ConversationID(conv.ID).Action(numan_log.ActionHydrate).Msg("left_conversation_l1_heal_from_l3_failed")
	}
	if healMem && memberErr != nil {
		numan_log.Warn(ctx).Err(memberErr).Dep(numan_log.DepRedis).ConversationID(conversationID).Action(numan_log.ActionHydrate).Msg("left_conversation_member_l1_heal_from_l3_failed")
	}

	// AUTO-GUÉRISON L2 en 1 seule goroutine + EnqueueDBBatch
	go func(c conversation_models.ConversationPayload, doConv bool, m member_models.MemberPayload, doMem bool) {
		backgroundCtx := numan_log.DetachContext(ctx)
		var items [2]redis.EnqueueItem
		n := 0
		if doConv {
			items[n] = redis.EnqueueItem{
				ID:           c.ID,
				PartitionKey: c.ID,
				Entity:       redis.EntityConversation,
				Action:       redis.ActionUpdate,
				Data:         c,
				Target:       redis.TargetMongo,
			}
			n++
		}
		if doMem {
			items[n] = redis.EnqueueItem{
				ID:           m.ID,
				PartitionKey: m.ConversationID,
				Entity:       redis.EntityMembers,
				Action:       redis.ActionUpdate,
				Data:         m,
				Target:       redis.TargetMongo,
			}
			n++
		}
		if errQueue := redis.EnqueueDBBatch(backgroundCtx, items[:n]); errQueue != nil {
			if doConv {
				numan_log.Warn(backgroundCtx).Err(errQueue).Dep(numan_log.DepRedis).ConversationID(c.ID).Action(numan_log.ActionHydrate).Msg("left_conversation_l2_heal_enqueue_failed")
			} else {
				numan_log.Warn(backgroundCtx).Err(errQueue).Dep(numan_log.DepRedis).ConversationID(m.ConversationID).Action(numan_log.ActionHydrate).Msg("left_conversation_member_l2_heal_enqueue_failed")
			}
		}
	}(conv, healConv, mem, healMem)
}
