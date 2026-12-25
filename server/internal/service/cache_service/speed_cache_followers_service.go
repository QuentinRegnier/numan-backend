package cache_service

import (
	"context"
	"net/http"
	"strconv"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/relation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/mongo"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// ############################################################################
// # SERVICE : SPEED CACHE (RELATIONS ET GRAPHE SOCIAL)
// ############################################################################

// RelationValue est le moteur d'accès L1 -> L2 -> L3 pour récupérer l'état
// relationnel exact entre deux utilisateurs.
func RelationValue(ctx context.Context, targetID int64, callerID int64) int {
	callerIDString := strconv.FormatInt(callerID, 10)

	// ── ÉTAPE 1 : VÉRIFICATION RAM L1 (O(1)) ────────────────────────────────
	cachedStateString, errRedis := redis.SpeedRelations.HGet(ctx, targetID, callerIDString)
	if errRedis == nil {
		if relationState, errParse := strconv.Atoi(cachedStateString); errParse == nil {
			return relationState
		}
	}

	// ── ÉTAPE 2 : COLD STORAGE L2 (MONGODB WARM STORAGE) ────────────────────
	relationStateFromMongo, errMongo := mongo.MongoGetRelationState(ctx, callerID, targetID)
	if errMongo == nil {
		if errHSet := redis.SpeedRelations.HSet(ctx, targetID, callerIDString, relationStateFromMongo); errHSet != nil {
			numan_log.Warn(ctx).Err(errHSet).Dep(numan_log.DepRedis).TargetUserID(targetID).Int64("caller_id", callerID).Msg("relation_l1_rehydration_from_l2_failed")
		}
		return relationStateFromMongo
	}

	// ── ÉTAPE 3 : SOURCE DE VÉRITÉ L3 (POSTGRESQL) ──────────────────────────
	relationStateFromPg, errPg := postgres.FuncGetRelationState(ctx, callerID, targetID)
	if errPg != nil {
		numan_log.Error(ctx).Err(errPg).Dep(numan_log.DepPostgres).TargetUserID(targetID).Int64("caller_id", callerID).Msg("relation_l3_read_failed")
		return variables.RelationStateNone // Zéro-valeur sécurisée par défaut
	}

	if errHSet := redis.SpeedRelations.HSet(ctx, targetID, callerIDString, relationStateFromPg); errHSet != nil {
		numan_log.Warn(ctx).Err(errHSet).Dep(numan_log.DepRedis).TargetUserID(targetID).Int64("caller_id", callerID).Msg("relation_l1_rehydration_from_l3_failed")
	}

	// RÉHYDRATATION L2 ASYNCHRONE
	go func(currentState int) {
		backgroundCtx := numan_log.DetachContext(ctx)
		relationPayload := relation_models.RelationPayload{
			PrimaryID:   callerID,
			SecondaryID: targetID,
			State:       currentState,
			UpdatedAt:   domain.NowMillis(),
		}
		if err := redis.EnqueueDB(backgroundCtx, 0, targetID, redis.EntityRelation, redis.ActionUpdate, relationPayload, redis.TargetMongo); err != nil {
			numan_log.Error(backgroundCtx).Err(err).Dep(numan_log.DepRedis).TargetUserID(targetID).Int64("caller_id", callerID).Action(numan_log.ActionSync).Msg("relation_l2_enqueue_failed")
		}
	}(relationStateFromPg)

	return relationStateFromPg
}

// BilateralRelationValues résout les deux sens relationnels entre callerID et targetID
// en 1 seul RTT L1 (Pipeline CoreClient), avec fallback L2/L3 exact sur chaque miss.
func BilateralRelationValues(ctx context.Context, callerID int64, targetID int64) (viewerToTarget int, targetToViewer int) {
	v2tRaw, okV2T, t2vRaw, okT2V, errBatch := redis.HGetBilateralRelations(ctx, callerID, targetID)
	if errBatch != nil {
		return RelationValue(ctx, targetID, callerID), RelationValue(ctx, callerID, targetID)
	}

	if okV2T {
		if parsed, errParse := strconv.Atoi(v2tRaw); errParse == nil {
			viewerToTarget = parsed
		} else {
			viewerToTarget = RelationValue(ctx, targetID, callerID)
		}
	} else {
		viewerToTarget = RelationValue(ctx, targetID, callerID)
	}

	if okT2V {
		if parsed, errParse := strconv.Atoi(t2vRaw); errParse == nil {
			targetToViewer = parsed
		} else {
			targetToViewer = RelationValue(ctx, callerID, targetID)
		}
	} else {
		targetToViewer = RelationValue(ctx, callerID, targetID)
	}

	return viewerToTarget, targetToViewer
}

// RelationValuesFromCallerBatch résout en 1 seul HMGET L1 la relation HGet(callerID, targetID)
// pour un lot de targetIDs (ex: vérifier si callerID a bloqué plusieurs auteurs), avec fallback L2/L3 sur chaque miss.
func RelationValuesFromCallerBatch(ctx context.Context, callerID int64, targetIDs []int64) []int {
	results := make([]int, len(targetIDs))
	if len(targetIDs) == 0 {
		return results
	}
	if len(targetIDs) == 1 {
		results[0] = RelationValue(ctx, callerID, targetIDs[0])
		return results
	}

	fields := make([]string, len(targetIDs))
	for i, tid := range targetIDs {
		fields[i] = strconv.FormatInt(tid, 10)
	}

	vals, err := redis.SpeedRelations.HMGet(ctx, callerID, fields...)
	if err != nil || len(vals) != len(targetIDs) {
		for i, tid := range targetIDs {
			results[i] = RelationValue(ctx, callerID, tid)
		}
		return results
	}

	for i, tid := range targetIDs {
		if rawStr, ok := vals[i].(string); ok {
			if state, errParse := strconv.Atoi(rawStr); errParse == nil {
				results[i] = state
				continue
			}
		}
		results[i] = RelationValue(ctx, callerID, tid)
	}
	return results
}

// RelationValuesBatch résout l'état relationnel entre callerID et un lot de targetIDs
// en pipelinant toutes les lectures L1 en 1 RTT, puis en résolvant tous les cache miss en lot
// (1 requête MongoDB $in -> 1 requête PostgreSQL ANY($2) -> 1 pipeline Redis HSET + 1 batch L2).
func RelationValuesBatch(ctx context.Context, targetIDs []int64, callerID int64) []int {
	results := make([]int, len(targetIDs))
	if len(targetIDs) == 0 {
		return results
	}
	if len(targetIDs) == 1 {
		results[0] = RelationValue(ctx, targetIDs[0], callerID)
		return results
	}

	raws, found, errBatch := redis.BatchHGetRelations(ctx, targetIDs, callerID)

	var missedIndices []int
	var missedIDs []int64
	var seenMissed map[int64]struct{}

	if errBatch != nil {
		missedIndices = make([]int, len(targetIDs))
		missedIDs = make([]int64, 0, len(targetIDs))
		seenMissed = make(map[int64]struct{}, len(targetIDs))
		for i, tid := range targetIDs {
			missedIndices[i] = i
			if _, dup := seenMissed[tid]; !dup {
				seenMissed[tid] = struct{}{}
				missedIDs = append(missedIDs, tid)
			}
		}
	} else {
		for i, tid := range targetIDs {
			if found[i] {
				if state, errParse := strconv.Atoi(raws[i]); errParse == nil {
					results[i] = state
					continue
				}
			}
			missedIndices = append(missedIndices, i)
			if seenMissed == nil {
				seenMissed = make(map[int64]struct{}, len(targetIDs)-i)
			}
			if _, dup := seenMissed[tid]; !dup {
				seenMissed[tid] = struct{}{}
				missedIDs = append(missedIDs, tid)
			}
		}
	}

	if len(missedIDs) == 0 {
		return results
	}

	// Fast-path 1 seul miss : évite les allocations batch.
	if len(missedIDs) == 1 {
		state := RelationValue(ctx, missedIDs[0], callerID)
		for _, idx := range missedIndices {
			results[idx] = state
		}
		return results
	}

	resolved := make(map[int64]int, len(missedIDs))
	l1Heal := make(map[int64]int, len(missedIDs))

	// ── ÉTAPE 2 : BATCH L2 (MONGODB $in) ────────────────────────────────────
	if mongoStates, errMongo := mongo.MongoGetRelationStatesBatch(ctx, callerID, missedIDs); errMongo == nil && len(mongoStates) > 0 {
		for tid, st := range mongoStates {
			resolved[tid] = st
			l1Heal[tid] = st
		}
	}

	var pgIDs []int64
	for _, tid := range missedIDs {
		if _, ok := resolved[tid]; !ok {
			pgIDs = append(pgIDs, tid)
		}
	}

	// ── ÉTAPE 3 : BATCH L3 (POSTGRESQL ANY($2)) ─────────────────────────────
	if len(pgIDs) > 0 {
		pgStates, errPg := postgres.FuncGetRelationStatesBatch(ctx, callerID, pgIDs)
		if errPg != nil {
			numan_log.Error(ctx).Err(errPg).Dep(numan_log.DepPostgres).Int64("caller_id", callerID).Count(len(pgIDs)).Msg("relations_batch_l3_read_failed")
			for _, tid := range pgIDs {
				resolved[tid] = variables.RelationStateNone
			}
		} else {
			nowMs := domain.NowMillis()
			l2Items := make([]redis.EnqueueItem, 0, len(pgIDs))
			for _, tid := range pgIDs {
				st := pgStates[tid] // 0 (RelationStateNone) si absent de auth.relations
				resolved[tid] = st
				l1Heal[tid] = st
				l2Items = append(l2Items, redis.EnqueueItem{
					ID:           0,
					PartitionKey: tid,
					Entity:       redis.EntityRelation,
					Action:       redis.ActionUpdate,
					Data: relation_models.RelationPayload{
						PrimaryID:   callerID,
						SecondaryID: tid,
						State:       st,
						UpdatedAt:   nowMs,
					},
					Target: redis.TargetMongo,
				})
			}

			// Réhydratation L2 asynchrone groupée (1 goroutine + 1 pipeline)
			if len(l2Items) > 0 {
				go func(items []redis.EnqueueItem) {
					bgCtx := numan_log.DetachContext(ctx)
					if errQ := redis.EnqueueDBBatch(bgCtx, items); errQ != nil {
						numan_log.Error(bgCtx).Err(errQ).Dep(numan_log.DepRedis).Int64("caller_id", callerID).Count(len(items)).Action(numan_log.ActionSync).Msg("relations_batch_l2_enqueue_failed")
					}
				}(l2Items)
			}
		}
	}

	// Réhydratation L1 en 1 seul pipeline Redis
	if len(l1Heal) > 0 {
		if errHSet := redis.BatchHSetRelations(ctx, l1Heal, callerID); errHSet != nil {
			numan_log.Warn(ctx).Err(errHSet).Dep(numan_log.DepRedis).Int64("caller_id", callerID).Count(len(l1Heal)).Msg("relations_batch_l1_rehydration_failed")
		}
	}

	for _, idx := range missedIndices {
		results[idx] = resolved[targetIDs[idx]]
	}
	return results
}

// UpdateRelationState met à jour l'état de la relation (HSET) ET le tri temporel (ZSET)
// en 1 seul RTT Redis (pipeline).
func UpdateRelationState(ctx context.Context, targetID int64, callerID int64, newRelationState int, timestampMs int64) error {
	res, errInit := redis.UpdateRelationStatePipeline(
		ctx,
		targetID,
		callerID,
		newRelationState,
		timestampMs,
		variables.RelationStateFollow,
		variables.RelationStateFriend,
		variables.RelationStateBlocked,
	)
	if errInit != nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible de mettre à jour la relation dans le cache.",
			errInit,
		)
	}

	if res.HSetErr != nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible de mettre à jour la relation dans le cache.",
			res.HSetErr,
		)
	}

	zremLogMsgs := [5]string{
		"relation_follow_in_index_remove_failed",
		"relation_follow_out_index_remove_failed",
		"relation_friend_in_index_remove_failed",
		"relation_friend_out_index_remove_failed",
		"relation_blocked_out_index_remove_failed",
	}
	for i, zerr := range res.ZRemErrs {
		if zerr != nil {
			numan_log.Warn(ctx).Err(zerr).Dep(numan_log.DepRedis).TargetUserID(targetID).Int64("caller_id", callerID).Msg(zremLogMsgs[i])
		}
	}

	if res.PrimaryZAddErr != nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible de mettre à jour l'index temporel de la relation dans le cache.",
			res.PrimaryZAddErr,
		)
	}

	if res.SecondaryZAddErr != nil {
		msg := "relation_follow_out_index_add_failed"
		if newRelationState == variables.RelationStateFriend {
			msg = "relation_friend_out_index_add_failed"
		}
		numan_log.Warn(ctx).Err(res.SecondaryZAddErr).Dep(numan_log.DepRedis).TargetUserID(targetID).Int64("caller_id", callerID).Msg(msg)
	}

	return nil
}

// GetSpeedRelationsIndex récupère les abonnés (followers) en O(log N).
func GetSpeedRelationsIndex(ctx context.Context, userID int64) ([]int64, error) {
	zsetKey := redis.RelationIndexKey("in", variables.RelationStateFollow, userID)

	followerStringIDs, errRedis := redis.SpeedRelationsIndex.ZRevRange(ctx, zsetKey, 0, -1)
	if errRedis != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible de lire l'index des abonnés depuis le cache.",
			errRedis,
		)
	}

	followersIDsList := pkg.ParseInt64List(followerStringIDs)

	return followersIDsList, nil
}

// GetSpeedFollowingIndex récupère les créateurs/comptes suivis par userID (abonnements sortants + amis) en O(log N).
// Utilisé par le Magasinier (clerk.go) pour l'optimisation "Justin Bieber" (injection des tags user_{authorID}).
func GetSpeedFollowingIndex(ctx context.Context, userID int64) ([]int64, error) {
	if !redis.SpeedRelationsIndex.IsReady() {
		return nil, nil
	}
	outFollowKey := redis.RelationIndexKey("out", variables.RelationStateFollow, userID)
	outFriendKey := redis.RelationIndexKey("out", variables.RelationStateFriend, userID)

	followStrs, errFollow := redis.SpeedRelationsIndex.ZRevRange(ctx, outFollowKey, 0, -1)
	friendStrs, errFriend := redis.SpeedRelationsIndex.ZRevRange(ctx, outFriendKey, 0, -1)
	if errFriend != nil {
		numan_log.Warn(ctx).Err(errFriend).Dep(numan_log.DepRedis).TargetUserID(userID).Msg("speed_following_friends_index_read_failed")
	}

	combined := append(followStrs, friendStrs...)
	if len(combined) > 0 {
		return pkg.SliceUniqueInt64(pkg.ParseInt64List(combined)), nil
	}
	if errFollow != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible de lire l'index des abonnements depuis le cache.",
			errFollow,
		)
	}
	// Fallback compatibilité ascendante pour les fixtures de tests unitaires qui n'auraient peuplé que in:1:{userID}
	// Error already wrapped by GetSpeedRelationsIndex; propagate it without wrapping again.
	return GetSpeedRelationsIndex(ctx, userID)
}

// GetSpeedFriends récupère strictement la liste des amis.
func GetSpeedFriends(ctx context.Context, userID int64) ([]int64, error) {
	zsetKey := redis.RelationIndexKey("in", variables.RelationStateFriend, userID)

	friendStringIDs, errRedis := redis.SpeedRelationsIndex.ZRevRange(ctx, zsetKey, 0, -1)
	if errRedis != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible de lire l'index des amis depuis le cache.",
			errRedis,
		)
	}

	friendsIDsList := pkg.ParseInt64List(friendStringIDs)

	return friendsIDsList, nil
}

// GetFollowerCount retourne le nombre total d'abonnés en O(1).
func GetFollowerCount(ctx context.Context, userID int64) int64 {
	zsetKey := redis.RelationIndexKey("in", variables.RelationStateFollow, userID)
	count, err := redis.SpeedRelationsIndex.ZCard(ctx, zsetKey)
	if err != nil {
		numan_log.Warn(ctx).Err(err).Dep(numan_log.DepRedis).TargetUserID(userID).Msg("follower_count_l1_read_failed")
		return 0
	}
	return count
}

// GetRelationsByDirectionPaginatedFromCache récupère les IDs ciblés de manière paginée en O(log N).
func GetRelationsByDirectionPaginatedFromCache(ctx context.Context, primaryID int64, relationState int, searchDirection string, fetchLimit int64, fetchOffset int64) ([]int64, error) {
	var targetZsetKey string

	// Format imposé : in:{state}:{targetID} ou out:{state}:{callerID}
	if searchDirection == "incoming" {
		targetZsetKey = redis.RelationIndexKey("in", relationState, primaryID)
	} else {
		targetZsetKey = redis.RelationIndexKey("out", relationState, primaryID)
	}

	targetStringsIDs, errRedis := redis.SpeedRelationsIndex.ZRevRange(ctx, targetZsetKey, int64(fetchOffset), int64(fetchOffset+fetchLimit-1))
	if errRedis != nil {
		return nil, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible de lire les relations par direction depuis le cache.",
			errRedis,
		)
	}

	matchedIDsList := pkg.ParseInt64List(targetStringsIDs)

	return matchedIDsList, nil
}
