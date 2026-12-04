package middleware

import (
	"context"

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

		ctx := context.Background()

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
				numan_log.Warn(ctx).Err(err).Str("client_ip", clientIP).Msg("Impossible de rafraîchir le TTL du rate limit")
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
					numan_log.Warn(ctx).Err(errPublish).Int64("user_id", callerID).Msg("Impossible de publier l'événement Trust Score anti-flood")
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
