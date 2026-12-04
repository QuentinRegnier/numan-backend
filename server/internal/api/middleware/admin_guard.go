package middleware

import (
	"context"
	"net"
	"os"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/gin-gonic/gin"
)

// AdminGuard vérifie que l'utilisateur est admin ET vient du VPN WireGuard.
func AdminGuard() gin.HandlerFunc {
	// Plage IP de ton réseau WireGuard (ex: défini dans .env)
	wireguardCIDR := os.Getenv("WIREGUARD_SUBNET")
	if wireguardCIDR == "" {
		wireguardCIDR = "10.8.0.0/24" // Fallback ou sécurité à définir
	}

	// Précompilation du CIDR au démarrage pour éviter de le parser à chaque requête
	_, wgNet, err := net.ParseCIDR(wireguardCIDR)
	if err != nil {
		// Fail-closed : aucun panic au démarrage, mais toutes les requêtes admin seront rejetées.
		numan_log.Error(context.Background()).Err(err).Str("wireguard_cidr", wireguardCIDR).Msg("CIDR WireGuard invalide configuré pour le middleware Admin ; bascule fail-closed")
	}

	return func(c *gin.Context) {
		// 1. VÉRIFICATION RÉSEAU (WireGuard)
		clientIP := net.ParseIP(c.ClientIP())
		if wgNet == nil || clientIP == nil || !wgNet.Contains(clientIP) {
			// On renvoie un 404 au lieu d'un 403 pour masquer l'existence même de la route
			numan_error.RespondWithError(c, numan_error.NewNotFound(numan_error.CodeNotFound, "Not Found", nil))
			return
		}

		// 2. VÉRIFICATION APPLICATIVE (Rôle Admin)
		userID, err := pkg.GetUserIDFromContext(c)
		if err != nil {
			// Error already wrapped by pkg.GetUserIDFromContext; propagate it without wrapping again.
			numan_error.RespondWithError(c, err)
			return
		}
		if userID <= 0 {
			numan_error.RespondWithError(c, numan_error.NewUnauthorized(numan_error.CodeUnauthorized, "Non authentifié", nil))
			return
		}

		userLite, err := cache_service.GetUserLite(c.Request.Context(), userID)
		if err != nil {
			// Error already wrapped by cache_service.GetUserLite; propagate it without wrapping again.
			numan_error.RespondWithError(c, err)
			return
		}

		// Grade Administrateur (4 ou fallback 1)
		if userLite.Grade != variables.UserGradeAdmin && userLite.Grade != variables.MemberRoleAdmin {
			numan_error.RespondWithError(c, numan_error.NewForbidden(numan_error.CodeForbidden, "Privilèges insuffisants.", nil))
			return
		}

		c.Set("user_grade", userLite.Grade)
		c.Next()
	}
}

// ModeratorGuard vérifie que l'utilisateur possède au moins le rang Modérateur (Grade >= 3 ou Admin).
func ModeratorGuard() gin.HandlerFunc {
	return func(c *gin.Context) {
		userID, err := pkg.GetUserIDFromContext(c)
		if err != nil {
			// Error already wrapped by pkg.GetUserIDFromContext; propagate it without wrapping again.
			numan_error.RespondWithError(c, err)
			return
		}
		if userID <= 0 {
			numan_error.RespondWithError(c, numan_error.NewUnauthorized(numan_error.CodeUnauthorized, "Non authentifié", nil))
			return
		}

		userLite, err := cache_service.GetUserLite(c.Request.Context(), userID)
		if err != nil {
			// Error already wrapped by cache_service.GetUserLite; propagate it without wrapping again.
			numan_error.RespondWithError(c, err)
			return
		}

		if userLite.Grade < variables.UserGradeModerator && userLite.Grade != variables.MemberRoleAdmin {
			numan_error.RespondWithError(c, numan_error.NewForbidden(numan_error.CodeForbidden, "Privilèges de modération requis.", nil))
			return
		}

		c.Set("user_grade", userLite.Grade)
		c.Next()
	}
}
