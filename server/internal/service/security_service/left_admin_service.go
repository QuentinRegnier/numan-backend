package security_service

import (
	"context"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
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

	// 2. CASCADE L1 (UsersAuth Tier 1 Core) -> L2 (MongoDB) -> L3 (PostgreSQL)
	userPayload, errUser := cache_service.GetUserAuthCascade(ctx, callerID)
	if errUser != nil {
		// Error already wrapped by GetUserAuthCascade; propagate it without wrapping again.
		return errUser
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
