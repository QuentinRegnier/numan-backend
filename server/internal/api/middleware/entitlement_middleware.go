package middleware

import (
	"context"
	"net/http"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/billing_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/gin-gonic/gin"
)

// ContextKeyBillingEntitlement stores the verified EntitlementView in Gin context for downstream handlers.
const ContextKeyBillingEntitlement = "billing_entitlement"

// EntitlementResolver resolves a user's authoritative time-evaluated EntitlementView.
type EntitlementResolver func(ctx context.Context, userID int64) (billing_models.EntitlementView, error)

// RequireEntitlementMiddleware enforces subscription entitlement authorization on paid routes.
//
// Mandatory execution order:
//  1. JWTMiddleware (authentication -> 401 Unauthorized)
//  2. RequireEntitlementMiddleware (authorization -> 403 Forbidden or 503 fail-closed)
//  3. Expensive business handler (NEVER invoked unless entitlement is verified)
func RequireEntitlementMiddleware(minTier string) gin.HandlerFunc {
	return RequireEntitlementWithResolver(minTier, cache_service.GetUserEntitlement)
}

// RequireEntitlementWithResolver builds an entitlement enforcement middleware with an injectable resolver.
func RequireEntitlementWithResolver(minTier string, resolver EntitlementResolver) gin.HandlerFunc {
	if resolver == nil {
		resolver = cache_service.GetUserEntitlement
	}
	return func(c *gin.Context) {
		callerID, err := pkg.GetUserIDFromContext(c)
		if err != nil {
			numan_error.RespondWithError(c, err)
			return
		}

		view, errRes := resolver(c.Request.Context(), callerID)
		if errRes != nil {
			numan_log.Warn(requestLogContext(c)).
				Err(errRes).
				TargetUserID(callerID).
				Str("required_tier", minTier).
				Msg("billing_entitlement_middleware_lookup_failed_closed")
			if appErr, ok := numan_error.AsAppError(errRes); ok && appErr.HTTPStatus >= 400 && appErr.HTTPStatus < 500 {
				numan_error.RespondWithError(c, appErr)
				return
			}
			numan_error.RespondWithError(c, numan_error.NewAppError(
				http.StatusServiceUnavailable,
				numan_error.CodeServiceUnavailable,
				"Unable to verify subscription entitlement right now.",
				errRes,
			))
			return
		}

		// Defensively re-evaluate time-based entitlement policy so a custom resolver
		// returning an expired/revoked EntitlementView can NEVER fail open.
		if view.Status != "" {
			view = billing_models.EvaluateEntitlementAt(view, billing_models.SubscriptionGracePeriod(), time.Now().UTC().UnixMilli())
		}

		if !billing_models.HasMinimumTier(view.Tier, minTier) {
			numan_log.Info(requestLogContext(c)).
				TargetUserID(callerID).
				Str("actual_tier", view.Tier).
				Str("actual_status", view.Status).
				Str("required_tier", minTier).
				Msg("billing_entitlement_access_denied")
			numan_error.RespondWithError(c, numan_error.NewForbidden(
				numan_error.CodeBillingEntitlementRequired,
				"An active subscription is required to access this feature.",
				nil,
			))
			return
		}

		c.Set(ContextKeyBillingEntitlement, view)
		c.Next()
	}
}
