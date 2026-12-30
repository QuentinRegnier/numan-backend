package post_service

import (
	"context"
	"sync"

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
	return GetUserPostsWithHook(ctx, callerID, input, nil)
}

// GetUserPostsWithHook retourne la timeline complète d'un utilisateur et invoque onPostIDs
// dès que les identifiants de posts candidats sont résolus (L1 ZSET ou L3 keyset), permettant
// à un appelant composite (ex: profile_service.GetProfile) de recouvrir des requêtes parallèles
// (likes/favoris) avec l'hydratation complète des posts.
func GetUserPostsWithHook(ctx context.Context, callerID int64, input post_models.GetUserPostsInput, onPostIDs func(postIDs []int64)) ([]post_models.GetPostOutput, error) {
	return GetUserPostsWithOptions(ctx, callerID, input, onPostIDs, nil)
}

// GetUserPostsWithOptions permet à un appelant composite (ex: profile_service.GetProfile) de
// transmettre des données déjà résolues (auteurs, avatars) et d'éviter toute relecture L1/L2/L3 redondante.
func GetUserPostsWithOptions(ctx context.Context, callerID int64, input post_models.GetUserPostsInput, onPostIDs func(postIDs []int64), hydrateOpts *HydratePostsOptions) ([]post_models.GetPostOutput, error) {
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
		if onPostIDs != nil {
			onPostIDs(postIDsList)
		}
		// Capture propre de l'erreur propagée par GetPosts au lieu de forcer "nil"
		outputs, err := GetPostsWithOptions(ctx, callerID, post_models.GetPostInput{PostIDs: postIDsList}, hydrateOpts)
		if err != nil {
			// Error already wrapped by GetPostsWithOptions; propagate it without wrapping again.
			return []post_models.GetPostOutput{}, err
		}
		return outputs, nil
	}

	// ── ÉTAPE 2 : FALLBACK ABSOLU L3 (POSTGRESQL) - CONTOURNEMENT MONGO ─────
	postsFromPostgres, errPg := postgres.FuncLoadUserPostsKeyset(ctx, input.TargetUserID, input.BeforeCreatedAt, input.BeforeID, input.Limit)
	if errPg != nil {
		// Error already wrapped by postgres.FuncLoadUserPostsKeyset; propagate it without wrapping again.
		return []post_models.GetPostOutput{}, errPg
	}

	// ── ÉTAPE 3 : HYDRATATION EN TEMPS RÉEL (PROTECTION & RECONSTRUCTION) ───
	if len(postsFromPostgres) == 0 {
		// Protection anti-fantôme même en mode force : on certifie le vide à Redis.
		if errEmpty := cache_service.MarkUserTimelineEmpty(ctx, input.TargetUserID); errEmpty != nil {
			numan_log.Warn(ctx).Err(errEmpty).Dep(numan_log.DepRedis).TargetUserID(input.TargetUserID).Msg("user_timeline_empty_marker_set_failed")
		}
		// Remplacement du "nil" : On lève une erreur NotFound explicite
		return []post_models.GetPostOutput{}, numan_error.NewNotFound(numan_error.CodeNotFound, "Aucune publication trouvée pour cet utilisateur.", nil)
	}

	if onPostIDs != nil {
		ids := make([]int64, len(postsFromPostgres))
		for i, p := range postsFromPostgres {
			ids[i] = p.ID
		}
		onPostIDs(ids)
	}

	// Réhydratation L1 (Timeline atomique 1 RTT + Object Cache) en parallèle avec l'hydratation des DTOs préchargés
	var (
		outputs    []post_models.GetPostOutput
		errHydrate error
		wg         sync.WaitGroup
	)
	wg.Add(3)
	go func() {
		defer wg.Done()
		if errReplace := cache_service.ReplaceUserTimeline(ctx, input.TargetUserID, postsFromPostgres); errReplace != nil {
			numan_log.Warn(ctx).Err(errReplace).Dep(numan_log.DepRedis).TargetUserID(input.TargetUserID).Msg("user_timeline_rebuild_add_posts_batch_failed")
		}
	}()
	go func() {
		defer wg.Done()
		if errSet := object_cache_service.SetPostsInObjectCacheBatch(ctx, postsFromPostgres); errSet != nil {
			numan_log.Warn(ctx).Err(errSet).Dep(numan_log.DepRedis).Action(numan_log.ActionHydrate).Msg("user_timeline_posts_l1_rehydrate_batch_failed")
		}
	}()
	go func() {
		defer wg.Done()
		// ── ÉTAPE 4 : HYDRATATION DIRECTE DES POSTS DÉJÀ CHARGÉS (ZÉRO RE-LECTURE L1) ──
		outputs, errHydrate = GetPostsWithPreloadedOptions(ctx, callerID, postsFromPostgres, hydrateOpts)
	}()
	wg.Wait()

	if errHydrate != nil {
		// Error already wrapped by GetPostsWithPreloadedOptions; propagate it without wrapping again.
		return []post_models.GetPostOutput{}, errHydrate
	}
	return outputs, nil
}
