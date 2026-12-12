package middleware

import (
	"fmt"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/moderation_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/gin-gonic/gin"
)

const (
	// Limite : 50 requêtes maximum
	rateLimitMaxRequests = 50
)

// RateLimiter empêche les attaques DDoS applicatives
func RateLimiter() gin.HandlerFunc {
	return func(c *gin.Context) {
		// On identifie l'utilisateur par son IP
		clientIP := c.ClientIP()

		ctx := requestLogContext(c)

		// Utilisation propre de la Collection RateLimits (DDD)
		count, err := redis.RateLimits.Incr(ctx, clientIP)
		if err != nil {
			// Fail-Open : on laisse passer si Redis plante pour ne pas bloquer l'API
			c.Next()
			return
		}

		// Si c'est la première requête, on rafraîchit le TTL (10s préconfiguré dans le manager)
		if count == 1 {
			err = redis.RateLimits.RefreshTTL(ctx, clientIP)
			if err != nil {
				numan_log.Warn(ctx).Err(err).Dep(numan_log.DepRedis).IP(clientIP).Msg("rate_limit_ttl_refresh_failed")
				c.Next()
				return
			}
		}

		// Si on dépasse la limite
		if count > rateLimitMaxRequests {
			// Pénalité Trust Score anti-flood automatique si utilisateur authentifié (§C.13 : -0.05)
			if callerID, errUser := pkg.GetUserIDFromContext(c); errUser == nil && callerID > 0 {
				if errPublish := moderation_service.PublishTrustScoreEvent(
					ctx,
					callerID,
					variables.TrustTriggerSpamDetectedAuto,
					callerID,
					"Blocage automatique anti-flood / spam applicatif",
				); errPublish != nil {
					numan_log.Warn(ctx).Err(errPublish).Dep(numan_log.DepRedis).TargetUserID(callerID).Msg("rate_limit_trust_score_publish_failed")
				}
			}

			errLimit := numan_error.NewTooManyRequests("Too many requests. Please calm down.", nil)
			numan_error.RespondWithError(c, errLimit)
			c.Abort()
			return
		}

		c.Next()
	}
}

// BillingMutationRateLimiter enforces a tighter per-user/IP rate limit on high-cost
// billing mutations (PSP checkout creation, mandate cancellation, vault PDF downloads).
func BillingMutationRateLimiter(scope string, maxRequests int64) gin.HandlerFunc {
	if maxRequests <= 0 {
		maxRequests = 10
	}
	return func(c *gin.Context) {
		ctx := requestLogContext(c)
		subject := c.ClientIP()
		if callerID, err := pkg.GetUserIDFromContext(c); err == nil && callerID > 0 {
			subject = fmt.Sprintf("u:%d", callerID)
		}
		key := fmt.Sprintf("billing:%s:%s", scope, subject)
		count, err := redis.RateLimits.Incr(ctx, key)
		if err != nil {
			numan_log.Warn(ctx).Err(err).Dep(numan_log.DepRedis).Str("scope", scope).Msg("billing_rate_limit_redis_degraded")
			c.Next()
			return
		}
		if count == 1 {
			if errTTL := redis.RateLimits.RefreshTTL(ctx, key); errTTL != nil {
				numan_log.Warn(ctx).Err(errTTL).Dep(numan_log.DepRedis).Str("scope", scope).Msg("billing_rate_limit_ttl_refresh_failed")
			}
		}
		if count > maxRequests {
			numan_error.RespondWithError(c, numan_error.NewTooManyRequests("Too many billing requests. Please retry shortly.", nil))
			c.Abort()
			return
		}
		c.Next()
	}
}
