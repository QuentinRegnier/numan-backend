package saved_service

import (
	"context"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/saved_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/sync_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// ############################################################################
// # SERVICE : AJOUT / RETRAIT DES FAVORIS (TOGGLE)
// ############################################################################

// ToggleSaved gère l'ajout et le retrait d'un post aux favoris de l'utilisateur.
func ToggleSaved(ctx context.Context, userID int64, postID int64, requestedAction string) error {
	_, err := ToggleSavedWithResult(ctx, userID, postID, requestedAction, "")
	return err
}

// ToggleSavedWithResult exécute l'ajout/retrait de favori avec journal FIFO atomique,
// idempotence client_mutation_id et diffusion live WSEnvelope (NL-7).
func ToggleSavedWithResult(ctx context.Context, userID int64, postID int64, requestedAction string, clientMutationID string) (sync_models.InteractionMutationResponse, error) {

	// ── ÉTAPE 0 : VALIDATION DU PAYLOAD ET DES PARAMÈTRES D'ENTRÉE ──────────
	if userID <= 0 {
		return sync_models.InteractionMutationResponse{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'identifiant de l'utilisateur doit être strictement positif.", nil)
	}
	saveInput := saved_models.SaveActionInput{PostID: postID, ClientMutationID: clientMutationID}
	if err := saveInput.Validate(); err != nil {
		return sync_models.InteractionMutationResponse{}, err
	}
	if requestedAction != variables.SavedActionSave && requestedAction != variables.SavedActionUnsave {
		return sync_models.InteractionMutationResponse{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Action de sauvegarde non reconnue.", nil)
	}

	// ── ÉTAPE 1 : VÉRIFICATION D'INTÉGRITÉ DU POST ──────────────────────────

	// On vérifie que le post existe bien en L1 pour éviter de sauvegarder un post fantôme
	if !object_cache_service.IsPostInObjectCache(ctx, postID) {
		return sync_models.InteractionMutationResponse{}, numan_error.NewNotFound(numan_error.CodeNotFound, "La publication est introuvable ou indisponible.", nil)
	}

	opCode := variables.InteractionOpSaveAdd
	if requestedAction == variables.SavedActionUnsave {
		opCode = variables.InteractionOpSaveRemove
	}

	// ── ÉTAPE 1B : JOURNAL FIFO ATOMIQUE & IDEMPOTENCE CLIENT_MUTATION_ID (NL-7) ──
	mutResp, errJournal := cache_service.RecordInteractionEventAndBroadcast(ctx, userID, opCode, postID, clientMutationID)
	if errJournal != nil {
		return sync_models.InteractionMutationResponse{}, errJournal
	}
	if mutResp.Replayed {
		return mutResp, nil
	}

	currentTime := domain.NowTime()
	savedRecordPayload := saved_models.SavedPayload{
		ID:        pkg.GenerateID(),
		UserID:    userID,
		PostID:    postID,
		CreatedAt: domain.TimeToMillis(currentTime),
	}
	if err := savedRecordPayload.Validate(); err != nil {
		return sync_models.InteractionMutationResponse{}, err
	}

	var redisActionType redis.ActionType

	// ── ÉTAPE 2 : TRAITEMENT L1 (RAM ZSET) ──────────────────────────────────

	if requestedAction == variables.SavedActionSave {
		redisActionType = redis.ActionCreate
		zsetScore := float64(domain.TimeToMillis(currentTime))
		if errCache := object_cache_service.AddSavedToZSET(ctx, userID, postID, zsetScore); errCache != nil {
			numan_log.Warn(ctx).Err(errCache).Dep(numan_log.DepRedis).PostID(postID).Msg("saved_zset_add_failed")
		}
	} else {
		redisActionType = redis.ActionDelete
		if errCache := object_cache_service.RemoveSavedFromZSET(ctx, userID, postID); errCache != nil {
			numan_log.Warn(ctx).Err(errCache).Dep(numan_log.DepRedis).PostID(postID).Msg("saved_zset_remove_failed")
		}
	}

	// ── ÉTAPE 3 : PERSISTANCE ASYNCHRONE (WRITE-BEHIND) ─────────────────────

	// PartitionKey = userID pour que le shard gérant cet utilisateur centralise ses favoris
	errQueue := redis.EnqueueDB(ctx, savedRecordPayload.ID, userID, redis.EntitySaved, redisActionType, savedRecordPayload, redis.TargetAll)
	if errQueue != nil {
		numan_log.Error(ctx).Err(errQueue).Dep(numan_log.DepRedis).PostID(postID).Msg("saved_toggle_enqueue_failed")
		return sync_models.InteractionMutationResponse{}, errQueue
	}

	return mutResp, nil
}
