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
	var memberPayload member_models.MemberPayload
	var isMemberFound bool

	// ── ÉTAPE 1 : TENTATIVE L1 (OBJECT CACHE - LFU) ─────────────────────────

	if cachedMember, err := object_cache_service.GetMemberFromObjectCache(ctx, conversationID, userID); err == nil && cachedMember.ID != 0 {
		memberPayload = cachedMember
		isMemberFound = true
	}

	// ── ÉTAPE 2 : CASCADE L2 (MONGODB WARM STORAGE) ─────────────────────────

	if !isMemberFound {
		if mongoMember, err := mongo.MongoGetMember(ctx, conversationID, userID); err == nil && mongoMember.ID != 0 {
			memberPayload = mongoMember
			isMemberFound = true
			if errSet := object_cache_service.SetMemberInObjectCache(ctx, memberPayload); errSet != nil {
				numan_log.Warn(ctx).Err(errSet).Int64("conv_id", conversationID).Int64("user_id", userID).Msg("Échec de l'auto-guérison L1 du membre depuis L2")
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
				numan_log.Warn(ctx).Err(errSet).Int64("conv_id", conversationID).Int64("user_id", userID).Msg("Échec de l'auto-guérison L1 du membre depuis L3")
			}

			// AUTO-GUÉRISON L2 (Asynchrone via Worker Mongo)
			go func(mem member_models.MemberPayload) {
				backgroundCtx := context.Background()
				if errQueue := redis.EnqueueDB(backgroundCtx, mem.ID, mem.ConversationID, redis.EntityMembers, redis.ActionUpdate, mem, redis.TargetMongo); errQueue != nil {
					numan_log.Warn(backgroundCtx).Err(errQueue).Int64("conv_id", mem.ConversationID).Int64("user_id", mem.UserID).Msg("Échec de l'auto-guérison L3->L2 du membre")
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
