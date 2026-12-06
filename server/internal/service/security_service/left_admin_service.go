package security_service

import (
	"context"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/auth_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/mongo"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// LeftAdmin vérifie en cascade L1 -> L2 -> L3 que l'appelant existe, est actif,
// et possède strictement le grade Administrateur (UserGradeAdmin = 4).
func LeftAdmin(ctx context.Context, callerID int64) error {
	if callerID <= 0 {
		return numan_error.NewUnauthorized(numan_error.CodeUnauthorized, "Utilisateur non authentifié.", nil)
	}

	// 1. TENTATIVE L1 (Speed Cache RAM O(1))
	if userLite, errL1 := cache_service.GetUserLite(ctx, callerID); errL1 == nil && userLite.ID != 0 {
		if userLite.Grade < variables.UserGradeAdmin {
			return numan_error.NewForbidden(
				numan_error.CodeForbidden,
				"Accès refusé : privilèges d'administrateur requis.",
				nil,
			)
		}
		return nil
	}

	// 2. FALLBACK L2 (MongoDB Warm Storage) -> L3 (PostgreSQL Cold Storage)
	userPayload, errMongo := mongo.MongoLoadUser(ctx, callerID, "", "", "")
	if errMongo != nil || userPayload.ID == 0 {
		var errPg error
		userPayload, errPg = postgres.FuncLoadUser(ctx, callerID, "", "", "")
		if errPg != nil {
			// Error already wrapped by FuncLoadUser; propagate it without wrapping again.
			return errPg
		}
		if userPayload.ID == 0 {
			return numan_error.NewNotFound(numan_error.CodeNotFound, "Compte utilisateur introuvable.", nil)
		}

		// Auto-guérison L3 -> L2 asynchrone
		go func(u auth_models.UserPayload) {
			bgCtx := numan_log.DetachContext(ctx)
			if errQueue := redis.EnqueueDB(bgCtx, u.ID, 0, redis.EntityUser, redis.ActionUpdate, u, redis.TargetMongo); errQueue != nil {
				numan_log.Warn(bgCtx).Err(errQueue).Dep(numan_log.DepRedis).Action(numan_log.ActionHydrate).Msg("left_admin_user_l2_heal_enqueue_failed")
			}
		}(userPayload)
	}

	if userPayload.Banned || userPayload.Desactivated {
		return numan_error.NewForbidden(numan_error.CodeForbidden, "Ce compte administrateur est suspendu ou désactivé.", nil)
	}

	if userPayload.Grade < variables.UserGradeAdmin {
		return numan_error.NewForbidden(
			numan_error.CodeForbidden,
			"Accès refusé : privilèges d'administrateur requis.",
			nil,
		)
	}

	return nil
}
