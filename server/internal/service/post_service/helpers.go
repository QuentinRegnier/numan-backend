package post_service

import (
	"context"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/compliance_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/post_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/mongo"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/compliance_service"
)

// ############################################################################
// # UTILITAIRES : HYDRATATION ET AUTO-GUÉRISON (DOMAINE POST)
// ############################################################################

// fetchPostsCascade gère la récupération L1 -> L2 -> L3 pour un batch d'IDs,
// tout en assurant l'auto-guérison batchée des couches supérieures si un cache miss survient.
func fetchPostsCascade(ctx context.Context, requestedPostIDs []int64) map[int64]post_models.PostPayload {
	resolvedPostsMap, toHealL1 := fetchPostsCascadeDeferredHeal(ctx, requestedPostIDs)
	if len(toHealL1) > 0 {
		if errSet := object_cache_service.SetPostsInObjectCacheBatch(ctx, toHealL1); errSet != nil {
			numan_log.Warn(ctx).Err(errSet).Dep(numan_log.DepRedis).Count(len(toHealL1)).Action(numan_log.ActionHydrate).Msg("posts_l1_heal_failed")
		}
	}
	return resolvedPostsMap
}

// fetchPostsCascadeDeferredHeal exécute la cascade L1 -> L2 -> L3 et renvoie séparément les posts
// à réhydrater en L1 afin que l'appelant puisse recouvrir SetPostsInObjectCacheBatch avec la vague 1
// (tout en attendant sa fin avant de retourner la réponse).
func fetchPostsCascadeDeferredHeal(ctx context.Context, requestedPostIDs []int64) (map[int64]post_models.PostPayload, []post_models.PostPayload) {
	resolvedPostsMap := make(map[int64]post_models.PostPayload, len(requestedPostIDs))
	if len(requestedPostIDs) == 0 {
		return resolvedPostsMap, nil
	}

	var postIDsMissingFromL1 []int64
	var toHealL1 []post_models.PostPayload

	// ── ÉTAPE 1 : TENTATIVE L1 BATCH (MGET RAM OBJECT CACHE SANS MAP INTERMÉDIAIRE) ─
	if len(requestedPostIDs) == 1 {
		if postPayload, errCache := object_cache_service.GetPostFromObjectCache(ctx, requestedPostIDs[0]); errCache == nil {
			resolvedPostsMap[requestedPostIDs[0]] = postPayload
		} else {
			postIDsMissingFromL1 = append(postIDsMissingFromL1, requestedPostIDs[0])
		}
	} else if raws, found, errMGet := redis.Posts.MGetInt64Strings(ctx, requestedPostIDs); errMGet == nil {
		for i, pid := range requestedPostIDs {
			if found[i] {
				var postPayload post_models.PostPayload
				if errUnmarshal := redis.UnmarshalMsgPackString(raws[i], &postPayload); errUnmarshal == nil {
					resolvedPostsMap[pid] = postPayload
					continue
				}
			}
			postIDsMissingFromL1 = append(postIDsMissingFromL1, pid)
		}
	} else {
		for _, postID := range requestedPostIDs {
			if postPayload, errCache := object_cache_service.GetPostFromObjectCache(ctx, postID); errCache == nil {
				resolvedPostsMap[postID] = postPayload
			} else {
				postIDsMissingFromL1 = append(postIDsMissingFromL1, postID)
			}
		}
	}

	if len(postIDsMissingFromL1) == 0 {
		return resolvedPostsMap, nil // Hit L1 à 100%, retour instantané
	}

	// ── ÉTAPE 2 : TENTATIVE L2 (MONGODB WARM STORAGE) ───────────────────────
	var postIDsMissingFromL2 []int64

	postsFromMongo, errMongo := mongo.MongoLoadPosts(ctx, postIDsMissingFromL1)
	if errMongo == nil && len(postsFromMongo) > 0 {
		for _, postPayload := range postsFromMongo {
			resolvedPostsMap[postPayload.ID] = postPayload
		}
		toHealL1 = append(toHealL1, postsFromMongo...)
	}

	// Identification du reliquat après le passage L2
	for _, postID := range postIDsMissingFromL1 {
		if _, isResolved := resolvedPostsMap[postID]; !isResolved {
			postIDsMissingFromL2 = append(postIDsMissingFromL2, postID)
		}
	}

	if len(postIDsMissingFromL2) == 0 {
		return resolvedPostsMap, toHealL1
	}

	// ── ÉTAPE 3 : SOURCE DE VÉRITÉ L3 (POSTGRESQL COLD STORAGE) ─────────────

	postsFromPostgres, errPg := postgres.FuncLoadPosts(ctx, postIDsMissingFromL2, len(postIDsMissingFromL2), 0)
	if errPg != nil {
		numan_log.Error(ctx).Err(errPg).Dep(numan_log.DepPostgres).Msg("posts_cascade_l3_fetch_failed")
		return resolvedPostsMap, toHealL1 // Retourne la map partielle pour limiter les dégâts
	}

	if len(postsFromPostgres) > 0 {
		l2Items := make([]redis.EnqueueItem, len(postsFromPostgres))
		for i, postPayload := range postsFromPostgres {
			resolvedPostsMap[postPayload.ID] = postPayload
			l2Items[i] = redis.EnqueueItem{
				ID:           postPayload.ID,
				PartitionKey: postPayload.UserID,
				Entity:       redis.EntityPost,
				Action:       redis.ActionUpdate,
				Data:         postPayload,
				Target:       redis.TargetMongo,
			}
		}

		toHealL1 = append(toHealL1, postsFromPostgres...)

		// AUTO-GUÉRISON L2 GROUPÉE (1 goroutine + 1 pipeline EnqueueDBBatch)
		go func(items []redis.EnqueueItem) {
			bgCtx := numan_log.DetachContext(ctx)
			if errQueue := redis.EnqueueDBBatch(bgCtx, items); errQueue != nil {
				numan_log.Warn(bgCtx).Err(errQueue).Dep(numan_log.DepRedis).Count(len(items)).Action(numan_log.ActionHydrate).Msg("posts_l2_heal_batch_enqueue_failed")
			}
		}(l2Items)
	}

	return resolvedPostsMap, toHealL1
}

// enqueuePostWithLCEN regroupe l'événement métier du post et le log technique LCEN
// dans un seul EnqueueDBBatch afin d'éviter un deuxième aller-retour Redis.
func enqueuePostWithLCEN(ctx context.Context, callerID int64, postID int64, action redis.ActionType, lcenAction int16, payload post_models.PostPayload) error {
	batchItems := make([]redis.EnqueueItem, 1, 2)
	batchItems[0] = redis.EnqueueItem{
		ID:     postID,
		Entity: redis.EntityPost,
		Action: action,
		Data:   payload,
		Target: redis.TargetAll,
	}
	lcenItem, lcenLabel, lcenOK := compliance_service.BuildLCENEnqueueItem(ctx, callerID, 0, lcenAction, compliance_models.LCENEntityPost, postID)
	if lcenOK {
		batchItems = append(batchItems, lcenItem)
	}
	if err := redis.EnqueueDBBatch(ctx, batchItems); err != nil {
		return err
	}
	if lcenOK {
		compliance_service.RecordLCENMetric(lcenLabel)
	}
	return nil
}
