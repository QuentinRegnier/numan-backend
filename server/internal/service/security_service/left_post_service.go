package security_service

import (
	"context"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/post_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/mongo"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
)

// ############################################################################
// # SERVICE DE SÉCURITÉ : DROITS DE PROPRIÉTÉ D'UNE PUBLICATION
// ############################################################################

// LeftPost récupère une publication complète (L1 -> L2 -> L3) et vérifie
// que l'utilisateur appelant en est bien l'auteur légitime.
func LeftPost(ctx context.Context, postID int64, userID int64) (post_models.PostPayload, error) {
	var postPayload post_models.PostPayload
	var isPostFound bool

	// ── ÉTAPE 1 : TENTATIVE L1 (OBJECT CACHE - LFU) ─────────────────────────

	if cachedPost, errCache := object_cache_service.GetPostFromObjectCache(ctx, postID); errCache == nil && cachedPost.ID != 0 {
		postPayload = cachedPost
		isPostFound = true
	} else {

		// ── ÉTAPE 2 : TENTATIVE L2 (MONGODB WARM STORAGE) ───────────────────

		mongoPostsList, errMongo := mongo.MongoLoadPosts(ctx, []int64{postID})
		if errMongo == nil && len(mongoPostsList) > 0 {
			postPayload = mongoPostsList[0]
			isPostFound = true

			// AUTO-GUÉRISON L1 (Immédiat en RAM dans une goroutine pour libérer le thread)
			go func(p post_models.PostPayload) {
				backgroundCtx := numan_log.DetachContext(ctx)
				if errSet := object_cache_service.SetPostInObjectCache(backgroundCtx, p); errSet != nil {
					numan_log.Warn(backgroundCtx).Err(errSet).Dep(numan_log.DepRedis).PostID(p.ID).Action(numan_log.ActionHydrate).Msg("left_post_l1_heal_from_l2_failed")
				}
			}(postPayload)

		} else {

			// ── ÉTAPE 3 : FALLBACK ABSOLU L3 (POSTGRESQL COLD STORAGE) ──────

			pgPostsList, errPg := postgres.FuncLoadPosts(ctx, []int64{postID}, 1, 0)
			if errPg != nil {
				// Error already wrapped by FuncLoadPosts; propagate it without wrapping again.
				return post_models.PostPayload{}, errPg
			}

			if len(pgPostsList) > 0 {
				postPayload = pgPostsList[0]
				isPostFound = true

				// AUTO-GUÉRISON L1 (Immédiat en RAM)
				if errSet := object_cache_service.SetPostInObjectCache(ctx, postPayload); errSet != nil {
					numan_log.Warn(ctx).Err(errSet).Dep(numan_log.DepRedis).PostID(postPayload.ID).Action(numan_log.ActionHydrate).Msg("left_post_l1_heal_from_l3_failed")
				}

				// AUTO-GUÉRISON L2 (Asynchrone via Worker Mongo)
				go func(p post_models.PostPayload) {
					backgroundCtx := numan_log.DetachContext(ctx)
					// PartitionKey = UserID pour le sharding des posts
					if errQueue := redis.EnqueueDB(backgroundCtx, p.ID, p.UserID, redis.EntityPost, redis.ActionUpdate, p, redis.TargetMongo); errQueue != nil {
						numan_log.Warn(backgroundCtx).Err(errQueue).Dep(numan_log.DepRedis).PostID(p.ID).Action(numan_log.ActionHydrate).Msg("left_post_l2_heal_enqueue_failed")
					}
				}(postPayload)
			}
		}
	}

	// ── ÉTAPE 4 : VÉRIFICATION DES RÈGLES DE SÉCURITÉ ───────────────────────

	if !isPostFound {
		return post_models.PostPayload{}, numan_error.NewNotFound(numan_error.CodeNotFound, "Publication introuvable ou supprimée.", nil)
	}

	if postPayload.UserID != userID {
		return post_models.PostPayload{}, numan_error.NewForbidden(numan_error.CodeForbidden, "Vous n'êtes pas autorisé à réaliser cette action sur cette publication.", nil)
	}

	return postPayload, nil
}
