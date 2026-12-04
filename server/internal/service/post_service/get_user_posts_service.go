package post_service

import (
	"context"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/post_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
)

// ############################################################################
// # SERVICE : RÉCUPÉRATION DE LA TIMELINE D'UN UTILISATEUR
// ############################################################################

// GetUserPosts retourne la timeline complète d'un utilisateur.
func GetUserPosts(ctx context.Context, callerID int64, input post_models.GetUserPostsInput) ([]post_models.GetPostOutput, error) {
	if err := input.Validate(); err != nil {
		// Error already wrapped by post_models.GetUserPostsInput.Validate; propagate it without wrapping again.
		return []post_models.GetPostOutput{}, err
	}
	if input.Limit == 0 {
		input.Limit = 50
	}

	// ── ÉTAPE 1 : TENTATIVE L1 (ZSET USER CACHE) ────────────────────────────
	var postIDsList []int64
	var errCache error

	// Sauf si contournement forcé par l'utilisateur (Force=true)
	if !input.Force {
		postIDsList, errCache = cache_service.GetTopUserPostIDs(ctx, input.TargetUserID, input.Offset, input.Limit)
	}

	// Si errCache == nil et sans force, on a tapé le cache (Même si la liste est vide grâce au marqueur).
	if errCache == nil && !input.Force {
		if len(postIDsList) == 0 {
			// Remplacement du "nil" : On lève une erreur NotFound explicite
			return []post_models.GetPostOutput{}, numan_error.NewNotFound(numan_error.CodeNotFound, "Aucune publication trouvée pour cet utilisateur.", nil)
		}
		// Capture propre de l'erreur propagée par GetPosts au lieu de forcer "nil"
		outputs, err := GetPosts(ctx, callerID, post_models.GetPostInput{PostIDs: postIDsList})
		if err != nil {
			// Error already wrapped by GetPosts; propagate it without wrapping again.
			return []post_models.GetPostOutput{}, err
		}
		return outputs, nil
	}

	// ── ÉTAPE 2 : FALLBACK ABSOLU L3 (POSTGRESQL) - CONTOURNEMENT MONGO ─────
	postsFromPostgres, errPg := postgres.FuncLoadUserPostsKeyset(ctx, input.TargetUserID, input.BeforeCreatedAt, input.BeforeID, input.Limit)
	if errPg != nil {
		numan_log.Error(ctx).Err(errPg).Int64("target_user_id", input.TargetUserID).Msg("Échec L3 lors de la récupération de la timeline utilisateur")
		// Error already wrapped by postgres.FuncLoadUserPostsKeyset; propagate it without wrapping again.
		return []post_models.GetPostOutput{}, errPg
	}

	// ── ÉTAPE 3 : HYDRATATION EN TEMPS RÉEL (PROTECTION & RECONSTRUCTION) ───
	if len(postsFromPostgres) == 0 {
		// Protection anti-fantôme même en mode force : on certifie le vide à Redis.
		if errEmpty := cache_service.MarkUserTimelineEmpty(ctx, input.TargetUserID); errEmpty != nil {
			numan_log.Warn(ctx).Err(errEmpty).Int64("target_user_id", input.TargetUserID).Msg("Échec du marquage L1 de la timeline utilisateur vide")
		}
		// Remplacement du "nil" : On lève une erreur NotFound explicite
		return []post_models.GetPostOutput{}, numan_error.NewNotFound(numan_error.CodeNotFound, "Aucune publication trouvée pour cet utilisateur.", nil)
	}

	// PURGE AVANT BATCH : On rase le ZSET pour écraser proprement un éventuel "-1" ou une liste corrompue.
	if errPurge := cache_service.PurgeUserTimeline(ctx, input.TargetUserID); errPurge != nil {
		numan_log.Warn(ctx).Err(errPurge).Int64("target_user_id", input.TargetUserID).Msg("Échec de la purge L1 de la timeline utilisateur avant reconstruction")
	}

	var recoveredPostIDs []int64
	for _, postPayload := range postsFromPostgres {
		// A. On reconstruit le ZSET de la timeline utilisateur de façon rectiligne.
		if errProfile := cache_service.AddPostToUserProfile(ctx, postPayload.UserID, postPayload.ID, float64(postPayload.CreatedAt)); errProfile != nil {
			numan_log.Warn(ctx).Err(errProfile).Int64("post_id", postPayload.ID).Int64("user_id", postPayload.UserID).Msg("Échec de la reconstruction L1 de la timeline utilisateur")
		}

		// B. On blinde la RAM L1 avec les payloads complets.
		if errSet := object_cache_service.SetPostInObjectCache(ctx, postPayload); errSet != nil {
			numan_log.Warn(ctx).Err(errSet).Int64("post_id", postPayload.ID).Msg("Échec de la réhydratation L1 du post lors de la reconstruction de timeline")
		}

		recoveredPostIDs = append(recoveredPostIDs, postPayload.ID)
	}

	// ── ÉTAPE 4 : RECYCLAGE DU SERVICE PRINCIPAL (100% CACHE HIT GARANTI) ───
	// Capture propre de l'erreur propagée par GetPosts au lieu de forcer "nil"
	outputs, err := GetPosts(ctx, callerID, post_models.GetPostInput{
		PostIDs: recoveredPostIDs,
	})
	if err != nil {
		// Error already wrapped by GetPosts; propagate it without wrapping again.
		return []post_models.GetPostOutput{}, err
	}
	return outputs, nil
}
