package post_service

import (
	"context"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/post_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/mongo"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
)

// ############################################################################
// # UTILITAIRES : HYDRATATION ET AUTO-GUÉRISON (DOMAINE POST)
// ############################################################################

// fetchPostsCascade gère la récupération L1 -> L2 -> L3 pour un batch d'IDs,
// tout en assurant l'auto-guérison des couches supérieures si un cache miss survient.
func fetchPostsCascade(ctx context.Context, requestedPostIDs []int64) map[int64]post_models.PostPayload {

	resolvedPostsMap := make(map[int64]post_models.PostPayload)
	var postIDsMissingFromL1 []int64

	// ── ÉTAPE 1 : TENTATIVE L1 (RAM OBJECT CACHE) ───────────────────────────
	for _, postID := range requestedPostIDs {
		if postPayload, errCache := object_cache_service.GetPostFromObjectCache(ctx, postID); errCache == nil {
			resolvedPostsMap[postID] = postPayload
		} else {
			postIDsMissingFromL1 = append(postIDsMissingFromL1, postID)
		}
	}

	if len(postIDsMissingFromL1) == 0 {
		return resolvedPostsMap // Hit L1 à 100%, retour instantané
	}

	// ── ÉTAPE 2 : TENTATIVE L2 (MONGODB WARM STORAGE) ───────────────────────
	var postIDsMissingFromL2 []int64

	postsFromMongo, errMongo := mongo.MongoLoadPosts(ctx, postIDsMissingFromL1)
	if errMongo == nil && len(postsFromMongo) > 0 {
		for _, postPayload := range postsFromMongo {
			resolvedPostsMap[postPayload.ID] = postPayload

			// AUTO-GUÉRISON L1 (RAM)
			if errSet := object_cache_service.SetPostInObjectCache(ctx, postPayload); errSet != nil {
				numan_log.Warn(ctx).Err(errSet).Dep(numan_log.DepRedis).PostID(postPayload.ID).Action(numan_log.ActionHydrate).Msg("post_l1_heal_from_l2_failed")
			}
		}
	}

	// Identification du reliquat après le passage L2
	for _, postID := range postIDsMissingFromL1 {
		if _, isResolved := resolvedPostsMap[postID]; !isResolved {
			postIDsMissingFromL2 = append(postIDsMissingFromL2, postID)
		}
	}

	if len(postIDsMissingFromL2) == 0 {
		return resolvedPostsMap
	}

	// ── ÉTAPE 3 : SOURCE DE VÉRITÉ L3 (POSTGRESQL COLD STORAGE) ─────────────

	postsFromPostgres, errPg := postgres.FuncLoadPosts(ctx, postIDsMissingFromL2, len(postIDsMissingFromL2), 0)
	if errPg != nil {
		numan_log.Error(ctx).Err(errPg).Dep(numan_log.DepPostgres).Msg("posts_cascade_l3_fetch_failed")
		return resolvedPostsMap // Retourne la map partielle pour limiter les dégâts
	}

	for _, postPayload := range postsFromPostgres {
		resolvedPostsMap[postPayload.ID] = postPayload

		// AUTO-GUÉRISON L1 (Synchrone en RAM)
		if errSet := object_cache_service.SetPostInObjectCache(ctx, postPayload); errSet != nil {
			numan_log.Warn(ctx).Err(errSet).Dep(numan_log.DepRedis).PostID(postPayload.ID).Action(numan_log.ActionHydrate).Msg("post_l1_heal_from_l3_failed")
		}

		// AUTO-GUÉRISON L2 (Asynchrone vers Mongo)
		go func(p post_models.PostPayload) {
			bgCtx := numan_log.DetachContext(ctx)
			if errQueue := redis.EnqueueDB(bgCtx, p.ID, p.UserID, redis.EntityPost, redis.ActionUpdate, p, redis.TargetMongo); errQueue != nil {
				numan_log.Warn(bgCtx).Err(errQueue).Dep(numan_log.DepRedis).PostID(p.ID).Action(numan_log.ActionHydrate).Msg("post_l2_heal_enqueue_failed")
			}
		}(postPayload)
	}

	return resolvedPostsMap
}
