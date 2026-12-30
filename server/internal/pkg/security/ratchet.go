package security

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strconv"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/mongo"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

func DeriveNextSecret(secretCurrent, secretLast, masterToken, firebaseInstallationID string) string {
	total := len(secretCurrent) + len(secretLast) + len(masterToken) + len(firebaseInstallationID)
	var stackBuf [256]byte
	var buf []byte
	if total <= len(stackBuf) {
		buf = stackBuf[:total]
	} else {
		buf = make([]byte, total)
	}
	n := copy(buf, secretCurrent)
	n += copy(buf[n:], secretLast)
	n += copy(buf[n:], masterToken)
	copy(buf[n:], firebaseInstallationID)

	sum := sha256.Sum256(buf)
	var hexBuf [sha256.Size * 2]byte
	hex.Encode(hexBuf[:], sum[:])
	return string(hexBuf[:])
}

// RotateRatchet effectue la rotation atomique et sécurisée avec Cascade L1->L2->L3
func RotateRatchet(ctx context.Context, userID int64, firebaseInstallationID string, clientCurrentSecret string, incomingJWT string) error {
	return RotateRatchetWithBatch(ctx, userID, firebaseInstallationID, clientCurrentSecret, incomingJWT, nil)
}

// RotateRatchetWithBatch effectue la rotation du ratchet et regroupe optionnellement des événements
// Write-Behind additionnels (ex: log LCEN) dans le même pipeline redis.EnqueueDBBatch.
func RotateRatchetWithBatch(ctx context.Context, userID int64, firebaseInstallationID string, clientCurrentSecret string, incomingJWT string, extraItems []redis.EnqueueItem) error {
	// Partage un unique timeout court de 2s pour les opérations L1 (Exists / Load / Set)
	// si le contexte appelant n'en possède pas déjà un plus court.
	if ctx == nil {
		ctx = context.Background()
	}
	if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > 2*time.Second {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
	}

	// 0. BOUCLIER NL-10 : VÉRIFICATION FAIL-CLOSED BLOCAGE UTILISATEUR & TOMBSTONE SESSION
	if errBlock := cache_service.CheckUserBlockedFailClosed(ctx, userID); errBlock != nil {
		return errBlock
	}
	idxKey := strconv.FormatInt(userID, 10) + ":" + firebaseInstallationID
	isRevoked, err := redis.SessionBlacklist.Exists(ctx, idxKey)
	if err != nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible de vérifier l'état de la session.",
			numan_error.Errorf("échec de la vérification de révocation de session (Redis) pour l'utilisateur %d: %w", userID, err),
		)
	}
	if isRevoked {
		return numan_error.NewForbidden(
			numan_error.CodeForbidden,
			"Session révoquée (déconnexion en cours).",
			numan_error.New("la session est blacklistée dans le cache L1 (tombstone)"),
		)
	}

	// 1. CASCADE L1 -> L2 -> L3 (Recherche sécurisée)
	sessionRaw, err := cache_service.LoadSessionFromCache(ctx, userID, firebaseInstallationID, "")
	if err != nil || sessionRaw.ID == 0 {
		sessionRaw, err = mongo.MongoLoadSession(ctx, userID, firebaseInstallationID, "", "")
		if err != nil || sessionRaw.ID == 0 {
			sessionRaw, err = postgres.FuncLoadSession(ctx, -1, userID, firebaseInstallationID, "")
			if err != nil || sessionRaw.ID == 0 {
				if err != nil {
					if _, ok := numan_error.AsAppError(err); ok {
						// Error already wrapped by postgres.FuncLoadSession; propagate it without wrapping again.
						return err
					}
				} else {
					err = numan_error.New("session introuvable dans aucune des couches (L1/L2/L3)")
				}
				return numan_error.NewNotFound(
					numan_error.CodeNotFound,
					"Session introuvable.",
					err,
				)
			}
		}
	}
	if sessionRaw.ExpiresAt > 0 && domain.NowMillis() > sessionRaw.ExpiresAt {
		return numan_error.NewUnauthorized(numan_error.CodeInvalidSession, "Session expirée.", nil)
	}

	// 2. VÉRIFICATION DE SYNCHRONISATION
	if sessionRaw.CurrentSecret != clientCurrentSecret {
		return numan_error.NewForbidden(
			numan_error.CodeForbidden,
			"Désynchronisation de sécurité détectée.",
			numan_error.Errorf("le secret fourni par le client ne correspond pas au secret actuel (session_id: %d)", sessionRaw.ID),
		)
	}

	// 3. ROTATION CRYPTOGRAPHIQUE
	var newCurrentSecret, newLastSecret string
	if sessionRaw.CurrentSecret != "" && sessionRaw.LastSecret != "" {
		newCurrentSecret = DeriveNextSecret(sessionRaw.CurrentSecret, sessionRaw.LastSecret, sessionRaw.MasterToken, sessionRaw.FirebaseInstallationID)
		newLastSecret = sessionRaw.CurrentSecret
	} else {
		newCurrentSecret = DeriveNextSecret(sessionRaw.FirebaseInstallationID, sessionRaw.MasterToken, sessionRaw.MasterToken, sessionRaw.FirebaseInstallationID)
		newLastSecret = sessionRaw.FirebaseInstallationID
	}

	sessionRaw.CurrentSecret = newCurrentSecret
	sessionRaw.LastSecret = newLastSecret
	sessionRaw.LastJWT = incomingJWT
	sessionRaw.ToleranceTime = domain.TimeToMillis(domain.NowTime().Add(time.Duration(variables.ToleranceTimeSeconds) * time.Second))

	// 4. SAUVEGARDE EN RAM (L1)
	if err := cache_service.SetSessionInCache(ctx, sessionRaw); err != nil {
		// Error already wrapped by cache_service.SetSessionInCache; propagate it without wrapping again.
		return err
	}

	// 5. PERSISTANCE ASYNCHRONE (L2 & L3)
	if len(extraItems) == 0 {
		if err := redis.EnqueueDB(ctx, sessionRaw.ID, userID, redis.EntitySession, redis.ActionUpdate, sessionRaw, redis.TargetAll); err != nil {
			// Error already wrapped by redis.EnqueueDB; propagate it without wrapping again.
			return err
		}
		return nil
	}

	items := make([]redis.EnqueueItem, 0, 1+len(extraItems))
	items = append(items, redis.EnqueueItem{
		ID:           sessionRaw.ID,
		PartitionKey: userID,
		Entity:       redis.EntitySession,
		Action:       redis.ActionUpdate,
		Data:         sessionRaw,
		Target:       redis.TargetAll,
	})
	items = append(items, extraItems...)
	if err := redis.EnqueueDBBatch(ctx, items); err != nil {
		// Error already wrapped by redis.EnqueueDBBatch; propagate it without wrapping again.
		return err
	}

	return nil
}

// ResetRatchet génère le premier secret dérivé suite à un Hard Reset (Rotation du MasterToken)
func ResetRatchet(newMasterToken, firebaseInstallationID string) (string, error) {
	if newMasterToken == "" || firebaseInstallationID == "" {
		return "", numan_error.NewBadRequest(
			numan_error.CodeInvalidPayload,
			"Paramètres manquants pour la rotation.",
			numan_error.New("newMasterToken ou firebaseInstallationID manquant"),
		)
	}
	firstDerivedSecret := DeriveNextSecret(firebaseInstallationID, newMasterToken, newMasterToken, firebaseInstallationID)
	return firstDerivedSecret, nil
}
