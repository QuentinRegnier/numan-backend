package saved_service

import (
	"context"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/saved_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// ############################################################################
// # SERVICE : AJOUT / RETRAIT DES FAVORIS (TOGGLE)
// ############################################################################

// ToggleSaved gère l'ajout et le retrait d'un post aux favoris de l'utilisateur.
// Utilise le cache L1 pour bloquer instantanément les fantômes.
func ToggleSaved(ctx context.Context, userID int64, postID int64, requestedAction string) error {

	// ── ÉTAPE 0 : VALIDATION DU PAYLOAD ET DES PARAMÈTRES D'ENTRÉE ──────────
	if userID <= 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'identifiant de l'utilisateur doit être strictement positif.", nil)
	}
	saveInput := saved_models.SaveActionInput{PostID: postID}
	if err := saveInput.Validate(); err != nil {
		// Error already wrapped by saved_models.SaveActionInput.Validate; propagate it without wrapping again.
		return err
	}
	if requestedAction != variables.SavedActionSave && requestedAction != variables.SavedActionUnsave {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Action de sauvegarde non reconnue.", nil)
	}

	// ── ÉTAPE 1 : VÉRIFICATION D'INTÉGRITÉ DU POST ──────────────────────────

	// On vérifie que le post existe bien en L1 pour éviter de sauvegarder un post fantôme
	if !object_cache_service.IsPostInObjectCache(ctx, postID) {
		return numan_error.NewNotFound(numan_error.CodeNotFound, "La publication est introuvable ou indisponible.", nil)
	}

	currentTime := domain.NowTime()
	savedRecordPayload := saved_models.SavedPayload{
		ID:        pkg.GenerateID(),
		UserID:    userID,
		PostID:    postID,
		CreatedAt: domain.TimeToMillis(currentTime),
	}
	if err := savedRecordPayload.Validate(); err != nil {
		// Error already wrapped by saved_models.SavedPayload.Validate; propagate it without wrapping again.
		return err
	}

	var redisActionType redis.ActionType

	// ── ÉTAPE 2 : TRAITEMENT L1 (RAM ZSET) ──────────────────────────────────

	if requestedAction == variables.SavedActionSave {
		redisActionType = redis.ActionCreate
		zsetScore := float64(domain.TimeToMillis(currentTime))
		if errCache := object_cache_service.AddSavedToZSET(ctx, userID, postID, zsetScore); errCache != nil {
			numan_log.Warn(ctx).Err(errCache).Int64("user_id", userID).Int64("post_id", postID).Msg("Échec de l'ajout du favori dans le ZSET L1")
		}
	} else {
		redisActionType = redis.ActionDelete
		if errCache := object_cache_service.RemoveSavedFromZSET(ctx, userID, postID); errCache != nil {
			numan_log.Warn(ctx).Err(errCache).Int64("user_id", userID).Int64("post_id", postID).Msg("Échec du retrait du favori du ZSET L1")
		}
	}

	// ── ÉTAPE 3 : PERSISTANCE ASYNCHRONE (WRITE-BEHIND) ─────────────────────

	// PartitionKey = userID pour que le shard gérant cet utilisateur centralise ses favoris
	errQueue := redis.EnqueueDB(ctx, savedRecordPayload.ID, userID, redis.EntitySaved, redisActionType, savedRecordPayload, redis.TargetAll)
	if errQueue != nil {
		numan_log.Error(ctx).Err(errQueue).Int64("post_id", postID).Msg("Échec du Write-Behind pour ToggleSaved")
		// Error already wrapped by redis.EnqueueDB; propagate it without wrapping again.
		return errQueue
	}

	return nil
}
