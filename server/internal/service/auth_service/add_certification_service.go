package auth_service

import (
	"context"
	"net/http"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/auth_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg/security"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/moderation_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// AddCertification gère le use case complet de la vérification de licence et d'attribution du badge.
func AddCertification(ctx context.Context, userID int64, input auth_models.AddCertificationInput) (auth_models.AddCertificationOutput, error) {
	if userID <= 0 {
		return auth_models.AddCertificationOutput{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'identifiant utilisateur est invalide.", nil)
	}
	if err := input.Validate(); err != nil {
		// Error already wrapped by AddCertificationInput.Validate; propagate it without wrapping again.
		return auth_models.AddCertificationOutput{}, err
	}

	// ÉTAPE 0 : CONTRÔLE ANTI BAN-EVASION SUR L'EMPREINTE HMAC DE LA CERTIFICATION
	certHash := security.HashCertification(input.Prestataire, input.CertificationID)
	if cache_service.IsCertificationHashBannedCascade(ctx, certHash) {
		numan_log.Warn(ctx).Int64(numan_log.LogKeyUserID, userID).Str("provider", input.Prestataire).Msg("certification_blocked_hard_ban_evasion")
		return auth_models.AddCertificationOutput{}, numan_error.NewForbidden(numan_error.CodeForbidden, "Cette certification ne peut pas être associée à ce compte.", nil)
	}

	// ÉTAPE 1 : SIMULATION DE L'APPEL EXTERNE AU PRESTATAIRE
	httpStatus, errCall := callFederationAPI(ctx, input.Prestataire, input.CertificationID)
	if errCall != nil || httpStatus != http.StatusOK {
		return auth_models.AddCertificationOutput{}, numan_error.NewForbidden(numan_error.CodeForbidden, "La fédération n'a pas pu valider votre certification. Vérifiez votre ID de licence.", errCall)
	}

	// ÉTAPE 2 : RÉCUPÉRATION DE L'UTILISATEUR (Cascade L1 UsersAuth -> L2 -> L3)
	userPayload, errUser := cache_service.GetUserAuthCascade(ctx, userID)
	if errUser != nil {
		// Error already wrapped by GetUserAuthCascade; propagate it without wrapping again.
		return auth_models.AddCertificationOutput{}, errUser
	}

	// ÉTAPE 3 : VÉRIFICATION ET ATTRIBUTION DU BADGE
	// On nettoie les inputs pour éviter toute injection
	badgeName := "certification_" + pkg.CleanStr(input.Prestataire)

	if userPayload.Badges == nil {
		userPayload.Badges = make(auth_models.UserBadges)
	}

	now := domain.NowTime()
	if existing, exists := userPayload.Badges[badgeName]; exists {
		// Conflit si la certification est toujours active (non expirée)
		if existing.ExpiresAt == nil || existing.ExpiresAt.After(now) {
			return auth_models.AddCertificationOutput{}, numan_error.NewConflict(numan_error.CodeConflict, "Vous possédez déjà cette certification.", nil)
		}
	}

	// Certification annuelle : attribution avec validité de 1 an + empreinte HMAC anti ban-evasion
	expiresAt := now.AddDate(1, 0, 0)
	userPayload.Badges[badgeName] = auth_models.BadgeMetadata{
		IssuedAt:  now,
		ExpiresAt: &expiresAt,
		CertHash:  certHash,
	}
	userPayload.UpdatedAt = domain.NowMillis()
	if err := userPayload.Validate(); err != nil {
		// Error already wrapped by UserPayload.Validate; propagate it without wrapping again.
		return auth_models.AddCertificationOutput{}, err
	}

	// ÉTAPE 4 : SYNCHRONISATION DES CACHES ET BDD

	// A. Mise à jour synchrone du cache L1 UsersAuth + éviction de UsersLite
	if errAuth := cache_service.SetUserAuthInCache(ctx, userPayload); errAuth != nil {
		numan_log.Warn(ctx).Err(errAuth).Dep(numan_log.DepRedis).Int64(numan_log.LogKeyUserID, userID).Msg("certification_user_auth_cache_set_failed")
	}
	errCache := redis.UsersLite.DeleteObject(ctx, userID)
	if errCache != nil {
		return auth_models.AddCertificationOutput{}, numan_error.NewInternal(errCache)
	}

	// B. Write-Behind (Propagation Asynchrone vers L2 MongoDB et L3 PostgreSQL)
	errQueue := redis.EnqueueDB(ctx, userPayload.ID, 0, redis.EntityUser, redis.ActionUpdate, userPayload, redis.TargetAll)
	if errQueue != nil {
		// Error already wrapped by EnqueueDB; propagate it without wrapping again.
		return auth_models.AddCertificationOutput{}, errQueue
	}

	// Bonus Trust Score pour certification officielle d'identité (§C.13 : +0.10)
	if errTrust := moderation_service.PublishTrustScoreEvent(
		ctx,
		userPayload.ID,
		variables.TrustTriggerVerifiedIdentity,
		userPayload.ID,
		"Certification officielle validée ("+badgeName+")",
	); errTrust != nil {
		numan_log.Warn(ctx).Err(errTrust).Str("badge", badgeName).Msg("certification_trust_score_publish_failed")
	}

	// Succès
	numan_log.Info(ctx).Str("badge", badgeName).Msg("certification_granted")

	return auth_models.AddCertificationOutput{
		Message: "Félicitations, votre certification a été validée !",
		Badges:  userPayload.Badges,
	}, nil
}

// callFederationAPI remplace temporairement le futur appel réseau
func callFederationAPI(ctx context.Context, prestataire string, certificationID string) (int, error) {
	numan_log.Debug(ctx).Str("provider", prestataire).Msg("federation_api_call_simulated")

	var response int

	switch prestataire {
	case "federation_francaise":
		// TODO: Remplacer par le véritable appel HTTP vers l'API de la fédération française
		response = http.StatusOK
	case "federation_allemande":
		// TODO: Remplacer par le véritable appel HTTP vers l'API de la fédération allemande
		response = http.StatusOK
	case "federation_espagnole":
		// TODO: Remplacer par le véritable appel HTTP vers l'API de la fédération espagnole
		response = http.StatusOK
	case "federation_italienne":
		// TODO: Remplacer par le véritable appel HTTP vers l'API de la fédération italienne
		response = http.StatusOK
	default:
		return http.StatusBadRequest, numan_error.New("prestataire non reconnu par le système")
	}

	return response, nil
}
