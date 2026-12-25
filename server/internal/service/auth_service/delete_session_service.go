package auth_service

import (
	"context"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/auth_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/compliance_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/compliance_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/realtime_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// ############################################################################
// # SERVICE : RÉVOCATION DE SESSION À DISTANCE
// ############################################################################

// RevokeSession vérifie la propriété et détruit une session active spécifique.
func RevokeSession(ctx context.Context, callerID int64, targetSessionID int64) error {
	if callerID <= 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'identifiant utilisateur est invalide.", nil)
	}
	deleteInput := auth_models.DeleteSessionInput{SessionID: targetSessionID}
	if err := deleteInput.Validate(); err != nil {
		// Error already wrapped by DeleteSessionInput.Validate; propagate it without wrapping again.
		return err
	}
	var sessionPayload auth_models.SessionsPayload

	// ── ÉTAPE 1 : TENTATIVE L1 (RAM) ─────────────────────────────────────────
	// On récupère la session pour vérifier à qui elle appartient et obtenir son FirebaseInstallationID
	errCache := redis.Sessions.GetObject(ctx, targetSessionID, &sessionPayload)

	if errCache != nil || sessionPayload.ID == 0 {
		// FALLBACK L3 : Si la session n'est plus en RAM, on interroge PostgreSQL (Source de Vérité)
		sessionPg, errPg := postgres.FuncLoadSession(ctx, targetSessionID, callerID, "", "")
		if errPg != nil {
			// Error already wrapped by FuncLoadSession; propagate it without wrapping again.
			return errPg
		}
		if sessionPg.ID == 0 {
			return numan_error.NewNotFound(numan_error.CodeNotFound, "La session est introuvable ou a déjà été révoquée.", nil)
		}
		sessionPayload = sessionPg
	}

	// ── ÉTAPE 2 : SÉCURITÉ ABSOLUE (Vérification de la Propriété) ──────────
	if sessionPayload.UserID != callerID {
		return numan_error.NewForbidden(numan_error.CodeForbidden, "Accès refusé : vous n'êtes pas le propriétaire de cette session.", nil)
	}

	// ── ÉTAPE 3 : PURGE DU CACHE L1 (Object + Index) ───────────────────────
	if err := cache_service.DeleteSessionFromCache(ctx, targetSessionID, sessionPayload.UserID, sessionPayload.FirebaseInstallationID); err != nil {
		// Error already wrapped by DeleteSessionFromCache; propagate it without wrapping again.
		return err
	}

	// ── ÉTAPE 4 : DÉCONNEXION TEMPS RÉEL (WebSockets) ──────────────────────
	// Le client recevra l'événement et fermera son application ou redirigera vers le login
	if err := realtime_service.DistributeToUsers(ctx, variables.NotificationSessionRevoked, map[string]int64{"session_id": targetSessionID}, []int64{callerID}); err != nil {
		// Error already wrapped by DistributeToUsers; propagate it without wrapping again.
		return err
	}

	// ── ÉTAPE 5 : PERSISTANCE ASYNCHRONE (Write-Behind en 1 seul pipeline) ──
	minimalPayloadForDeletion := auth_models.SessionsPayload{ID: targetSessionID, UserID: callerID}

	batch := make([]redis.EnqueueItem, 0, 2)
	batch = append(batch, redis.EnqueueItem{
		ID:           targetSessionID,
		PartitionKey: callerID,
		Entity:       redis.EntitySession,
		Action:       redis.ActionDelete,
		Data:         minimalPayloadForDeletion,
		Target:       redis.TargetAll,
	})
	lcenItem, lcenLabel, lcenOK := compliance_service.BuildLCENEnqueueItem(ctx, callerID, targetSessionID, compliance_models.LCENActionLogout, compliance_models.LCENEntitySession, targetSessionID)
	if lcenOK {
		batch = append(batch, lcenItem)
	}

	if errQueue := redis.EnqueueDBBatch(ctx, batch); errQueue != nil {
		// Error already wrapped by EnqueueDBBatch; propagate it without wrapping again.
		return errQueue
	}
	if lcenOK {
		compliance_service.RecordLCENMetric(lcenLabel)
	}

	return nil
}
