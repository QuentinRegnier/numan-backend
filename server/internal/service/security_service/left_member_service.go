package security_service

import (
	"context"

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
// # SERVICE DE SÉCURITÉ : DROITS DE PARTICIPATION DU MEMBRE
// ############################################################################

// LeftMember vérifie que l'utilisateur fait partie de la conversation
// et retourne son profil de membre complet (L1 -> L2 -> L3) pour analyse.
func LeftMember(ctx context.Context, conversationID int64, userID int64) (member_models.MemberPayload, error) {
	return leftMemberInternal(ctx, conversationID, userID, false, true)
}

// LeftMemberSkipL1 est identique à LeftMember mais saute la lecture L1 initiale lorsque
// l'appelant vient déjà de constater un cache miss L1 via MGET.
func LeftMemberSkipL1(ctx context.Context, conversationID int64, userID int64) (member_models.MemberPayload, error) {
	return leftMemberInternal(ctx, conversationID, userID, true, true)
}

// LeftMemberRoleCheck vérifie l'appartenance et le rôle sans déclencher le CountDocuments de recount
// unread_count sur MongoDB. Ne réhydrate pas le L1 depuis L2 afin de ne jamais stocker un unread_count périmé.
func LeftMemberRoleCheck(ctx context.Context, conversationID int64, userID int64) (member_models.MemberPayload, error) {
	return leftMemberInternal(ctx, conversationID, userID, false, false)
}

func leftMemberInternal(ctx context.Context, conversationID int64, userID int64, skipL1 bool, recountUnread bool) (member_models.MemberPayload, error) {
	var memberPayload member_models.MemberPayload
	var isMemberFound bool

	// ── ÉTAPE 1 : TENTATIVE L1 (OBJECT CACHE - LFU) ─────────────────────────

	if !skipL1 {
		if cachedMember, err := object_cache_service.GetMemberFromObjectCache(ctx, conversationID, userID); err == nil && cachedMember.ID != 0 {
			memberPayload = cachedMember
			isMemberFound = true
		}
	}

	// ── ÉTAPE 2 : CASCADE L2 (MONGODB WARM STORAGE) ─────────────────────────

	if !isMemberFound {
		var mongoMember member_models.MemberPayload
		var err error
		if recountUnread {
			mongoMember, err = mongo.MongoGetMember(ctx, conversationID, userID)
		} else {
			mongoMember, err = mongo.MongoGetMemberNoRecount(ctx, conversationID, userID)
		}
		if err == nil && mongoMember.ID != 0 {
			memberPayload = mongoMember
			isMemberFound = true
			if recountUnread {
				if errSet := object_cache_service.SetMemberInObjectCache(ctx, memberPayload); errSet != nil {
					numan_log.Warn(ctx).Err(errSet).Dep(numan_log.DepRedis).ConversationID(conversationID).Action(numan_log.ActionHydrate).Msg("left_member_l1_heal_from_l2_failed")
				}
			}
		}
	}

	// ── ÉTAPE 3 : CASCADE ABSOLUE L3 (POSTGRESQL COLD STORAGE) ──────────────

	if !isMemberFound {
		pgMember, errPg := postgres.FuncGetMember(ctx, conversationID, userID)
		if errPg != nil {
			// Error already wrapped by FuncGetMember; propagate it without wrapping again.
			return member_models.MemberPayload{}, errPg
		}

		if pgMember.ID != 0 {
			memberPayload = pgMember
			isMemberFound = true

			// AUTO-GUÉRISON L1 (Immédiat en RAM)
			if errSet := object_cache_service.SetMemberInObjectCache(ctx, memberPayload); errSet != nil {
				numan_log.Warn(ctx).Err(errSet).Dep(numan_log.DepRedis).ConversationID(conversationID).Action(numan_log.ActionHydrate).Msg("left_member_l1_heal_from_l3_failed")
			}

			// AUTO-GUÉRISON L2 (Asynchrone via Worker Mongo)
			go func(mem member_models.MemberPayload) {
				backgroundCtx := numan_log.DetachContext(ctx)
				if errQueue := redis.EnqueueDB(backgroundCtx, mem.ID, mem.ConversationID, redis.EntityMembers, redis.ActionUpdate, mem, redis.TargetMongo); errQueue != nil {
					numan_log.Warn(backgroundCtx).Err(errQueue).Dep(numan_log.DepRedis).ConversationID(mem.ConversationID).Action(numan_log.ActionHydrate).Msg("left_member_l2_heal_enqueue_failed")
				}
			}(memberPayload)
		}
	}

	// ── ÉTAPE 4 : VÉRIFICATION DES RÈGLES DE PARTICIPATION ──────────────────

	if !isMemberFound {
		return member_models.MemberPayload{}, numan_error.NewForbidden(numan_error.CodeForbidden, "Accès refusé : vous n'êtes pas membre de cette conversation.", nil)
	}

	// Si le rôle est négatif (ex: Banni -2, Quitté -1, Rejeté -4)
	if memberPayload.Role < variables.MemberRoleNormal {
		return member_models.MemberPayload{}, numan_error.NewForbidden(numan_error.CodeForbidden, "Accès refusé : vous êtes banni ou ne faites plus partie de cette conversation.", nil)
	}

	return memberPayload, nil
}
