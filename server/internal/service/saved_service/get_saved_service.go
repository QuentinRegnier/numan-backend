package saved_service

import (
	"context"
	"sync"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/post_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/saved_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/mongo"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/post_service"
)

// ############################################################################
// # SERVICE : RÉCUPÉRATION DES PUBLICATIONS SAUVEGARDÉES
// ############################################################################

// GetSavedPosts récupère la liste paginée des favoris d'un utilisateur
// avec la garantie d'auto-guérison en cascade L1 -> L2 -> L3.
func GetSavedPosts(ctx context.Context, callerID int64, input saved_models.GetSavedInput) ([]post_models.GetPostOutput, error) {
	if callerID <= 0 {
		return nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'identifiant de l'utilisateur doit être strictement positif.", nil)
	}
	if err := input.Validate(); err != nil {
		// Error already wrapped by saved_models.GetSavedInput.Validate; propagate it without wrapping again.
		return nil, err
	}
	if input.Limit == 0 {
		input.Limit = 50
	}
	var targetPostIDs []int64
	var zsetHealItems []redis.ZAddItem
	var zsetHealLogMsg string

	// ── ÉTAPE 1 : TENTATIVE L1 (RAM REDIS ZSET) ─────────────────────────────

	cachedPostIDs, errCache := object_cache_service.GetSavedPostIDs(ctx, callerID, input.Offset, input.Limit)
	if errCache == nil && len(cachedPostIDs) > 0 {
		targetPostIDs = cachedPostIDs
	} else {

		// ── ÉTAPE 2 : FALLBACK L2 (MONGODB WARM STORAGE) ────────────────────
		savedPayloadsFromMongo, errMongo := mongo.MongoLoadSavedPosts(ctx, callerID, input.Limit, input.Offset)

		if errMongo == nil && len(savedPayloadsFromMongo) > 0 {
			targetPostIDs = make([]int64, 0, len(savedPayloadsFromMongo))
			zsetHealItems = make([]redis.ZAddItem, 0, len(savedPayloadsFromMongo))
			for _, savedPayload := range savedPayloadsFromMongo {
				targetPostIDs = append(targetPostIDs, savedPayload.PostID)
				zsetHealItems = append(zsetHealItems, redis.ZAddItem{
					Score:  float64(savedPayload.CreatedAt),
					Member: savedPayload.PostID,
				})
			}
			zsetHealLogMsg = "saved_zset_l1_heal_from_l2_failed"
		} else {

			// ── ÉTAPE 3 : FALLBACK ABSOLU L3 (POSTGRESQL COLD STORAGE) ──────
			savedPayloadsFromPostgres, errPg := postgres.FuncLoadSavedPostsKeyset(ctx, callerID, input.BeforeCreatedAt, input.BeforeID, input.Limit)
			if errPg != nil {
				// Error already wrapped by postgres.FuncLoadSavedPostsKeyset; propagate it without wrapping again.
				return nil, errPg
			}

			if len(savedPayloadsFromPostgres) > 0 {
				targetPostIDs = make([]int64, 0, len(savedPayloadsFromPostgres))
				zsetHealItems = make([]redis.ZAddItem, 0, len(savedPayloadsFromPostgres))
				l2HealItems := make([]redis.EnqueueItem, 0, len(savedPayloadsFromPostgres))
				for _, savedPayload := range savedPayloadsFromPostgres {
					targetPostIDs = append(targetPostIDs, savedPayload.PostID)
					zsetHealItems = append(zsetHealItems, redis.ZAddItem{
						Score:  float64(savedPayload.CreatedAt),
						Member: savedPayload.PostID,
					})

					// PartitionKey = UserID pour centraliser les favoris d'un même utilisateur
					l2HealItems = append(l2HealItems, redis.EnqueueItem{
						ID:           savedPayload.ID,
						PartitionKey: savedPayload.UserID,
						Entity:       redis.EntitySaved,
						Action:       redis.ActionUpdate,
						Data:         savedPayload,
						Target:       redis.TargetMongo,
					})
				}
				zsetHealLogMsg = "saved_zset_l1_heal_from_l3_failed"

				// AUTO-GUÉRISON L2 (Asynchrone en un seul batch via Workers)
				go func(items []redis.EnqueueItem) {
					backgroundCtx := numan_log.DetachContext(ctx)
					if errQueue := redis.EnqueueDBBatch(backgroundCtx, items); errQueue != nil {
						numan_log.Warn(backgroundCtx).Err(errQueue).Dep(numan_log.DepRedis).Action(numan_log.ActionHydrate).Msg("saved_l2_heal_enqueue_failed")
					}
				}(l2HealItems)
			}
		}
	}

	// ── ÉTAPE 4 : COUPE-CIRCUIT (AUCUN FAVORI) ──────────────────────────────

	if len(targetPostIDs) == 0 {
		return []post_models.GetPostOutput{}, nil
	}

	// ── ÉTAPE 5 : DÉLÉGATION AU POST_SERVICE + AUTO-GUÉRISON L1 EN PARALLÈLE ─
	// post_service.GetPosts ne lit jamais redis.Saved ; on chevauche donc le RTT
	// AddSavedToZSETBatch avec l'hydratation des posts, tout en joignant healWG
	// avant le retour HTTP (garantie 100 % synchrone avant réponse, zéro fuite).
	var healWG sync.WaitGroup
	if len(zsetHealItems) > 0 {
		healWG.Add(1)
		go func(items []redis.ZAddItem, logMsg string) {
			defer healWG.Done()
			if errRehydrate := object_cache_service.AddSavedToZSETBatch(ctx, callerID, items); errRehydrate != nil {
				numan_log.Warn(ctx).Err(errRehydrate).Dep(numan_log.DepRedis).Action(numan_log.ActionHydrate).Msg(logMsg)
			}
		}(zsetHealItems, zsetHealLogMsg)
	}
	defer healWG.Wait()

	// On passe la liste d'IDs au pipeline unifié GetPosts qui va s'occuper :
	// - De vérifier les droits d'accès
	// - De filtrer les posts supprimés ou restreints (abonnés/amis)
	// - De générer les URLs S3/MinIO signées (HMAC)
	// - D'hydrater les commentaires
	requestInput := post_models.GetPostInput{
		PostIDs: targetPostIDs,
	}

	hydratedPostsResults, err := post_service.GetPosts(ctx, callerID, requestInput)
	if err != nil {
		// Error already wrapped by post_service.GetPosts; propagate it without wrapping again.
		return nil, err
	}

	return hydratedPostsResults, nil
}
