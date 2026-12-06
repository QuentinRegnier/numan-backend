package middleware

import (
	"os"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
)

func parseJWTSubjectID(raw any) (int64, bool) {
	switch v := raw.(type) {
	case int64:
		return v, v > 0
	case int:
		return int64(v), v > 0
	case float64:
		id := int64(v)
		return id, id > 0
	case string:
		id, err := pkg.ParseInt64Strict(v)
		return id, err == nil && id > 0
	default:
		return 0, false
	}
}

func JWTMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		tokenString := c.GetHeader("Authorization")
		if tokenString == "" {
			numan_error.RespondWithError(c, numan_error.NewUnauthorized(numan_error.CodeMissingToken, "Authorization header manquant.", nil))
			c.Abort()
			return
		}

		if len(tokenString) > 7 && tokenString[:7] == "Bearer " {
			tokenString = tokenString[7:]
		}

		keyFunc := func(token *jwt.Token) (interface{}, error) {
			if _, ok := token.Method.(*jwt.SigningMethodHMAC); !ok {
				return nil, numan_error.NewUnauthorized(numan_error.CodeInvalidSigningAlgorithm, "Algorithme JWT invalide.", nil)
			}
			return []byte(os.Getenv("JWT_SECRET")), nil
		}

		token, err := jwt.Parse(tokenString, keyFunc)
		if err != nil {
			if appErr, ok := numan_error.AsAppError(err); ok {
				// Error already wrapped by keyFunc; propagate it without wrapping again.
				numan_error.RespondWithError(c, appErr)
				c.Abort()
				return
			}
			if numan_error.Is(err, jwt.ErrTokenExpired) {
				numan_error.RespondWithError(c, numan_error.NewUnauthorized(numan_error.CodeExpiredToken, "Token expiré.", err))
				c.Abort()
				return
			}
			numan_error.RespondWithError(c, numan_error.NewUnauthorized(numan_error.CodeInvalidToken, "Token invalide.", err))
			c.Abort()
			return
		}
		if !token.Valid {
			numan_error.RespondWithError(c, numan_error.NewUnauthorized(numan_error.CodeInvalidToken, "Token invalide.", nil))
			c.Abort()
			return
		}

		claims, ok := token.Claims.(jwt.MapClaims)
		if !ok || !token.Valid {
			numan_error.RespondWithError(c, numan_error.NewUnauthorized(numan_error.CodeInvalidClaims, "Claims invalides.", nil))
			c.Abort()
			return
		}

		if exp, ok := claims["exp"].(float64); ok {
			if domain.NowTime().After(time.Unix(int64(exp), 0)) {
				numan_error.RespondWithError(c, numan_error.NewUnauthorized(numan_error.CodeExpiredToken, "Token expiré.", nil))
				c.Abort()
				return
			}
		}

		// EXTRACTION DES DONNÉES CLÉS
		userID, okSub := parseJWTSubjectID(claims["sub"])
		if !okSub {
			numan_error.RespondWithError(c, numan_error.NewUnauthorized(numan_error.CodeInvalidClaims, "Claims invalides.", nil))
			c.Abort()
			return
		}
		c.Set("userID", userID)

		dev, okDev := claims["dev"].(string)
		if !okDev || dev == "" {
			numan_error.RespondWithError(c, numan_error.NewUnauthorized(numan_error.CodeObsoleteToken, "Token format obsolete (missing device info).", nil))
			c.Abort()
			return
		}
		c.Set("firebaseInstallationID", dev)

		if c.Request != nil {
			c.Request = c.Request.WithContext(numan_log.WithUserID(c.Request.Context(), userID))
		}

		c.Next()
	}
}
