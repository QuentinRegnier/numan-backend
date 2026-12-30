package object_cache_service

import (
	"context"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/post_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/mongo"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// ############################################################################
// # PIPELINE D'HYDRATATION GLOBAL : L1 (REDIS) -> L2 (MONGO) -> L3 (POSTGRES)
// ############################################################################

// GetPostsView exécute le pipeline d'hydratation optimisé pour une liste d'IDs de publications
// (L1 MGetInt64Strings + décodeur MsgPack poolé -> L2 MongoDB + 1 pipeline SetPostsInObjectCacheBatch
// -> L3 PostgreSQL + 1 pipeline L1 + 1 goroutine EnqueueDBBatch), en garantissant strictement
// l'ordre de targetPostIDs.
func GetPostsView(ctx context.Context, targetPostIDs []int64) ([]post_models.PostPayload, error) {
	n := len(targetPostIDs)
	if n == 0 {
		return []post_models.PostPayload{}, nil
	}

	redisCtx := ctx
	if redisCtx == nil {
		redisCtx = context.Background()
	}

	finalPosts := make([]post_models.PostPayload, n)
	var stackResolved [64]bool
	var resolved []bool
	if n <= len(stackResolved) {
		resolved = stackResolved[:n]
	} else {
		resolved = make([]bool, n)
	}

	var missingFromL1 []int64
	var seenMissing map[int64]struct{}
	addMissing := func(id int64) {
		if seenMissing == nil {
			seenMissing = make(map[int64]struct{}, n)
		}
		if _, dup := seenMissing[id]; !dup {
			seenMissing[id] = struct{}{}
			missingFromL1 = append(missingFromL1, id)
		}
	}

	// ── ÉTAPE 1 : NIVEAU 1 (REDIS MGET SANS COPIE []byte NI MAP INTERMÉDIAIRE) ─
	raws, found, errMGet := redis.Posts.MGetInt64Strings(redisCtx, targetPostIDs)
	if errMGet != nil {
		numan_log.Warn(redisCtx).Err(errMGet).Dep(numan_log.DepRedis).Msg("posts_l1_mget_failed")
		for _, pid := range targetPostIDs {
			addMissing(pid)
		}
	} else {
		var stackHasVec [64]bool
		var hasVec []bool
		if n <= len(stackHasVec) {
			hasVec = stackHasVec[:n]
		} else {
			hasVec = make([]bool, n)
		}
		vecCount := 0
		for i := range targetPostIDs {
			if found[i] && msgpackHasNonEmptyVector(raws[i]) {
				hasVec[i] = true
				vecCount++
			}
		}

		dim := variables.VectorDimTotal
		var slab []float32
		if vecCount > 0 {
			slab = make([]float32, vecCount*dim)
		}
		off := 0
		for i, postID := range targetPostIDs {
			if found[i] {
				if hasVec[i] && len(slab) > 0 {
					finalPosts[i].Vector = slab[off : off : off+dim]
				}
				if errDecode := redis.UnmarshalMsgPackString(raws[i], &finalPosts[i]); errDecode == nil {
					resolved[i] = true
					if hasVec[i] && len(slab) > 0 {
						off += dim
					}
					continue
				} else {
					finalPosts[i] = post_models.PostPayload{}
					numan_log.Warn(redisCtx).Err(errDecode).Dep(numan_log.DepRedis).PostID(postID).Msg("post_l1_unmarshal_failed")
				}
			}
			addMissing(postID)
		}
	}

	// Fast-path : 100% hit L1 -> zéro map intermédiaire, zéro copie de struct
	if len(missingFromL1) == 0 {
		return finalPosts, nil
	}

	fallbackMap := make(map[int64]post_models.PostPayload, len(missingFromL1))

	// ── ÉTAPE 2 : NIVEAU 2 (MONGO FALLBACK WARM STORAGE) ───────────────────
	var stillMissingPostIDs []int64

	mongoPostsList, errMongo := mongo.MongoLoadPosts(redisCtx, missingFromL1)
	if errMongo == nil {
		for _, mongoPost := range mongoPostsList {
			fallbackMap[mongoPost.ID] = mongoPost
		}
		if len(mongoPostsList) > 0 {
			// PROMOTION L2 -> L1 EN 1 SEUL PIPELINE (évite N goroutines + N RTT SET)
			if errSet := SetPostsInObjectCacheBatch(redisCtx, mongoPostsList); errSet != nil {
				numan_log.Warn(redisCtx).Err(errSet).Dep(numan_log.DepRedis).Count(len(mongoPostsList)).Action(numan_log.ActionHydrate).Msg("posts_l1_rehydration_from_l2_failed")
			}
		}
		for _, missingID := range missingFromL1 {
			if _, ok := fallbackMap[missingID]; !ok {
				stillMissingPostIDs = append(stillMissingPostIDs, missingID)
			}
		}
	} else {
		numan_log.Warn(redisCtx).Err(errMongo).Dep(numan_log.DepMongo).Count(len(missingFromL1)).Msg("posts_l2_fallback_failed")
		stillMissingPostIDs = missingFromL1 // Si Mongo plante, on cherchera tout dans Postgres
	}

	// ── ÉTAPE 3 : NIVEAU 3 (POSTGRESQL FALLBACK COLD STORAGE) ──────────────
	if len(stillMissingPostIDs) > 0 {
		numan_log.Debug(redisCtx).Dep(numan_log.DepPostgres).Count(len(stillMissingPostIDs)).Msg("posts_l2_cache_miss_fallback_l3")

		postgresPostsList, errPg := postgres.FuncLoadPosts(redisCtx, stillMissingPostIDs, len(stillMissingPostIDs), 0)
		if errPg != nil {
			numan_log.Error(redisCtx).Err(errPg).Dep(numan_log.DepPostgres).Count(len(stillMissingPostIDs)).Msg("posts_l3_fallback_failed")
		} else if len(postgresPostsList) > 0 {
			l2Items := make([]redis.EnqueueItem, len(postgresPostsList))
			for i, postgresPost := range postgresPostsList {
				fallbackMap[postgresPost.ID] = postgresPost
				l2Items[i] = redis.EnqueueItem{
					ID:           postgresPost.ID,
					PartitionKey: postgresPost.UserID,
					Entity:       redis.EntityPost,
					Action:       redis.ActionUpdate,
					Data:         postgresPost,
					Target:       redis.TargetMongo,
				}
			}

			// 1. Réparer Redis L1 en 1 seul pipeline
			if errSet := SetPostsInObjectCacheBatch(redisCtx, postgresPostsList); errSet != nil {
				numan_log.Warn(redisCtx).Err(errSet).Dep(numan_log.DepRedis).Count(len(postgresPostsList)).Action(numan_log.ActionHydrate).Msg("posts_l1_rehydration_from_l3_failed")
			}

			// 2. Réparer Mongo L2 en 1 seule goroutine + 1 seul pipeline EnqueueDBBatch
			go func(items []redis.EnqueueItem) {
				bgRoutineCtx := numan_log.DetachContext(redisCtx)
				if errQueue := redis.EnqueueDBBatch(bgRoutineCtx, items); errQueue != nil {
					numan_log.Error(bgRoutineCtx).Err(errQueue).Dep(numan_log.DepRedis).Count(len(items)).Action(numan_log.ActionSync).Msg("posts_l2_enqueue_batch_failed")
				}
			}(l2Items)
		}
	}

	// ── ÉTAPE 4 : ASSEMBLAGE FINAL STRICT IN-PLACE (GARANTIE DE L'ORDRE DES IDs) ─
	writeIdx := 0
	for i, targetID := range targetPostIDs {
		if resolved[i] {
			if writeIdx != i {
				finalPosts[writeIdx] = finalPosts[i]
			}
			writeIdx++
			continue
		}
		if postPayload, isFound := fallbackMap[targetID]; isFound {
			finalPosts[writeIdx] = postPayload
			writeIdx++
		}
	}
	for i := writeIdx; i < n; i++ {
		finalPosts[i] = post_models.PostPayload{}
	}

	return finalPosts[:writeIdx], nil
}
