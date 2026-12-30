package cache_service

import (
	"context"
	"net/http"
	"sync"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/auth_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/mongo"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
)

// ############################################################################
// # SERVICE : USER AUTH CACHE (Tier 1 Core HA — NoTTL — UserPayload complet)
// ############################################################################
//
// Séparation stricte des rôles :
//   - redis.UsersLite ("speed_cache:user:lite") : profil public allégé (0 secret).
//   - redis.UsersAuth ("user_cache:auth")       : profil complet UserPayload
//     (PasswordHash, TOTPSecret, TwoFactorMethod, Email, Phone, Banned),
//     répliqué en Tier 1 Core (NoTTL) et réservé aux services internes
//     (auth, 2FA, settings, admin, modération, sync, billing).

// SetUserAuthInCache écrit un UserPayload complet en Tier 1 Core (NoTTL).
func SetUserAuthInCache(ctx context.Context, userPayload auth_models.UserPayload) error {
	if userPayload.ID <= 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'identifiant utilisateur est invalide.", nil)
	}
	if redis.UsersAuth == nil || !redis.UsersAuth.IsReady() {
		return nil
	}
	if err := redis.UsersAuth.SetObjectInt64(ctx, userPayload.ID, userPayload); err != nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible de sauvegarder le profil utilisateur dans le cache L1.",
			err,
		)
	}
	return nil
}

// InvalidateUserAuthCache supprime l'entrée L1 Tier 1 Core d'un utilisateur
// (à utiliser sur les patches partiels comme banPatch ou lors d'un effacement).
func InvalidateUserAuthCache(ctx context.Context, userID int64) error {
	if userID <= 0 || redis.UsersAuth == nil || !redis.UsersAuth.IsReady() {
		return nil
	}
	if err := redis.UsersAuth.DeleteObject(ctx, userID); err != nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible d'invalider le profil utilisateur dans le cache L1.",
			err,
		)
	}
	return nil
}

// GetUserAuthCascade charge un UserPayload complet en cascade stricte :
// L1 (Redis Tier 1 Core UsersAuth) -> L2 (MongoDB) -> L3 (PostgreSQL),
// avec réhydratation synchrone L1 et auto-guérison asynchrone L2.
func GetUserAuthCascade(ctx context.Context, userID int64) (auth_models.UserPayload, error) {
	if userID <= 0 {
		return auth_models.UserPayload{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'identifiant utilisateur est invalide.", nil)
	}

	// 1. L1 — Redis Tier 1 Core (UsersAuth, NoTTL)
	if redis.UsersAuth != nil && redis.UsersAuth.IsReady() {
		var cached auth_models.UserPayload
		if errL1 := redis.UsersAuth.GetObjectInt64(ctx, userID, &cached); errL1 == nil && cached.ID != 0 {
			return cached, nil
		}
	}

	// 2. L2 — MongoDB
	userPayload, errMongo := mongo.MongoLoadUser(ctx, userID, "", "", "")
	if errMongo == nil && userPayload.ID != 0 {
		if errSet := SetUserAuthInCache(ctx, userPayload); errSet != nil {
			numan_log.Warn(ctx).Err(errSet).Dep(numan_log.DepRedis).Entity("user", userID).Action(numan_log.ActionHydrate).Msg("user_auth_l1_hydrate_from_l2_failed")
		}
		return userPayload, nil
	}
	if errMongo != nil {
		if appErr, ok := numan_error.AsAppError(errMongo); !ok || appErr.Code != numan_error.CodeNotFound {
			numan_log.Warn(ctx).Err(errMongo).Dep(numan_log.DepMongo).Entity("user", userID).Msg("user_auth_l2_load_failed")
		}
	}

	// 3. L3 — PostgreSQL
	userPayload, errPg := postgres.FuncLoadUser(ctx, userID, "", "", "")
	if errPg != nil {
		// Error already wrapped by FuncLoadUser; propagate it without wrapping again.
		return auth_models.UserPayload{}, errPg
	}
	if userPayload.ID == 0 {
		return auth_models.UserPayload{}, numan_error.NewNotFound(numan_error.CodeNotFound, "Utilisateur introuvable.", nil)
	}

	// Réhydratation L1 synchrone + auto-guérison L2 asynchrone
	if errSet := SetUserAuthInCache(ctx, userPayload); errSet != nil {
		numan_log.Warn(ctx).Err(errSet).Dep(numan_log.DepRedis).Entity("user", userPayload.ID).Action(numan_log.ActionHydrate).Msg("user_auth_l1_hydrate_from_l3_failed")
	}
	if errQueue := redis.EnqueueDB(ctx, userPayload.ID, 0, redis.EntityUser, redis.ActionUpdate, userPayload, redis.TargetMongo); errQueue != nil {
		numan_log.Warn(ctx).Err(errQueue).Dep(numan_log.DepRedis).Entity("user", userPayload.ID).Action(numan_log.ActionHydrate).Msg("user_auth_l2_heal_enqueue_failed")
	}

	return userPayload, nil
}

// GetUsersAuthBatch charge un lot de UserPayload en cascade stricte :
// L1 MGET (UsersAuth) -> L2 MongoDB ($in, BSON direct) -> L3 PostgreSQL (parallélisme borné),
// avec réhydratation L1 batchée et auto-guérison L2 asynchrone batchée.
func GetUsersAuthBatch(ctx context.Context, userIDs []int64) ([]auth_models.UserPayload, []bool) {
	n := len(userIDs)
	if n == 0 {
		return nil, nil
	}
	if n == 1 {
		u, err := GetUserAuthCascade(ctx, userIDs[0])
		if err != nil {
			return []auth_models.UserPayload{{}}, []bool{false}
		}
		return []auth_models.UserPayload{u}, []bool{true}
	}

	users := make([]auth_models.UserPayload, n)
	okFlags := make([]bool, n)
	firstIdxByID := make(map[int64]int, n)
	var dupIdxByID map[int64][]int
	uniqueIDs := make([]int64, 0, n)

	recordMiss := func(uid int64, i int) {
		if _, seen := firstIdxByID[uid]; !seen {
			firstIdxByID[uid] = i
			uniqueIDs = append(uniqueIDs, uid)
		} else {
			if dupIdxByID == nil {
				dupIdxByID = make(map[int64][]int, 4)
			}
			dupIdxByID[uid] = append(dupIdxByID[uid], i)
		}
	}

	assignByID := func(u auth_models.UserPayload) {
		if idx, ok := firstIdxByID[u.ID]; ok {
			users[idx] = u
			okFlags[idx] = true
			if dups := dupIdxByID[u.ID]; len(dups) > 0 {
				for _, di := range dups {
					users[di] = u
					okFlags[di] = true
				}
			}
		}
	}

	// 1. L1 MGET
	mgetOK := false
	if redis.UsersAuth != nil && redis.UsersAuth.IsReady() {
		if raws, found, errMGet := redis.UsersAuth.MGetInt64Strings(ctx, userIDs); errMGet == nil {
			mgetOK = true
			for i, uid := range userIDs {
				if uid <= 0 {
					continue
				}
				if found[i] {
					if errUn := redis.UnmarshalMsgPackString(raws[i], &users[i]); errUn == nil && users[i].ID != 0 {
						okFlags[i] = true
						continue
					}
				}
				recordMiss(uid, i)
			}
		}
	}
	if !mgetOK {
		for i, uid := range userIDs {
			if uid > 0 {
				recordMiss(uid, i)
			}
		}
	}
	if len(uniqueIDs) == 0 {
		return users, okFlags
	}

	l1Heal := make(map[int64]any, len(uniqueIDs))
	var pgIDs []int64

	// 2. L2 MongoDB ($in, décodage BSON direct)
	if mongoUsers, errMongo := mongo.MongoLoadUsersByIDs(ctx, uniqueIDs); errMongo == nil && len(mongoUsers) > 0 {
		for _, mu := range mongoUsers {
			l1Heal[mu.ID] = mu
			assignByID(mu)
		}
	}
	for _, uid := range uniqueIDs {
		if !okFlags[firstIdxByID[uid]] {
			pgIDs = append(pgIDs, uid)
		}
	}

	// 3. L3 PostgreSQL (1 seule requête batch ANY($1), avec fallback unitaire en cas d'erreur de vue/fake)
	if len(pgIDs) > 0 {
		var l2Items []redis.EnqueueItem
		if pgUsers, errPg := postgres.FuncLoadUsersByIDs(ctx, pgIDs); errPg == nil {
			l2Items = make([]redis.EnqueueItem, 0, len(pgUsers))
			for _, u := range pgUsers {
				if u.ID == 0 {
					continue
				}
				l1Heal[u.ID] = u
				assignByID(u)
				l2Items = append(l2Items, redis.EnqueueItem{
					ID:           u.ID,
					PartitionKey: 0,
					Entity:       redis.EntityUser,
					Action:       redis.ActionUpdate,
					Data:         u,
					Target:       redis.TargetMongo,
				})
			}
		} else {
			const maxWorkers = 8
			workers := min(len(pgIDs), maxWorkers)
			var (
				wg   sync.WaitGroup
				mu   sync.Mutex
				jobs = make(chan int64, len(pgIDs))
			)
			l2Items = make([]redis.EnqueueItem, 0, len(pgIDs))
			for _, uid := range pgIDs {
				jobs <- uid
			}
			close(jobs)

			wg.Add(workers)
			for w := 0; w < workers; w++ {
				go func() {
					defer wg.Done()
					for uid := range jobs {
						u, errUnit := postgres.FuncLoadUser(ctx, uid, "", "", "")
						if errUnit != nil || u.ID == 0 {
							continue
						}
						mu.Lock()
						l1Heal[u.ID] = u
						assignByID(u)
						l2Items = append(l2Items, redis.EnqueueItem{
							ID:           u.ID,
							PartitionKey: 0,
							Entity:       redis.EntityUser,
							Action:       redis.ActionUpdate,
							Data:         u,
							Target:       redis.TargetMongo,
						})
						mu.Unlock()
					}
				}()
			}
			wg.Wait()
		}

		if len(l2Items) > 0 {
			go func(items []redis.EnqueueItem) {
				bgCtx := numan_log.DetachContext(ctx)
				if errQueue := redis.EnqueueDBBatch(bgCtx, items); errQueue != nil {
					numan_log.Warn(bgCtx).Err(errQueue).Dep(numan_log.DepRedis).Count(len(items)).Action(numan_log.ActionHydrate).Msg("user_auth_batch_l2_heal_enqueue_failed")
				}
			}(l2Items)
		}
	}

	if len(l1Heal) > 0 && redis.UsersAuth != nil && redis.UsersAuth.IsReady() {
		if errSet := redis.UsersAuth.SetMany(ctx, l1Heal); errSet != nil {
			numan_log.Warn(ctx).Err(errSet).Dep(numan_log.DepRedis).Action(numan_log.ActionHydrate).Msg("user_auth_batch_l1_hydrate_failed")
		}
	}

	return users, okFlags
}

// GetUsersAuthBatchSkipL1 charge un lot d'identifiants utilisateurs directement depuis L2 (MongoDB $in)
// puis L3 (PostgreSQL ANY($1)), sans ré-interroger Redis L1 (utile après un pipeline L1 groupé).
// Déclenche l'auto-guérison L2 asynchrone pour les hits L3. Si hydrateL1 est false, l'appelant se charge
// d'écrire les profils trouvés dans redis.UsersAuth (ex. dans son propre pipeline d'écriture).
func GetUsersAuthBatchSkipL1(ctx context.Context, userIDs []int64, hydrateL1 bool) map[int64]auth_models.UserPayload {
	if len(userIDs) == 0 {
		return nil
	}

	uniqueIDs := make([]int64, 0, len(userIDs))
	seen := make(map[int64]struct{}, len(userIDs))
	for _, uid := range userIDs {
		if uid <= 0 {
			continue
		}
		if _, ok := seen[uid]; !ok {
			seen[uid] = struct{}{}
			uniqueIDs = append(uniqueIDs, uid)
		}
	}
	if len(uniqueIDs) == 0 {
		return nil
	}

	found := make(map[int64]auth_models.UserPayload, len(uniqueIDs))

	// 1. L2 MongoDB ($in, décodage BSON direct)
	if mongoUsers, errMongo := mongo.MongoLoadUsersByIDs(ctx, uniqueIDs); errMongo == nil && len(mongoUsers) > 0 {
		for _, mu := range mongoUsers {
			if mu.ID > 0 {
				found[mu.ID] = mu
			}
		}
	}

	var pgIDs []int64
	for _, uid := range uniqueIDs {
		if _, ok := found[uid]; !ok {
			pgIDs = append(pgIDs, uid)
		}
	}

	// 2. L3 PostgreSQL (1 seule requête batch ANY($1), avec fallback unitaire en cas d'erreur de vue/fake)
	if len(pgIDs) > 0 {
		var l2Items []redis.EnqueueItem
		if pgUsers, errPg := postgres.FuncLoadUsersByIDs(ctx, pgIDs); errPg == nil {
			l2Items = make([]redis.EnqueueItem, 0, len(pgUsers))
			for _, u := range pgUsers {
				if u.ID == 0 {
					continue
				}
				found[u.ID] = u
				l2Items = append(l2Items, redis.EnqueueItem{
					ID:           u.ID,
					PartitionKey: 0,
					Entity:       redis.EntityUser,
					Action:       redis.ActionUpdate,
					Data:         u,
					Target:       redis.TargetMongo,
				})
			}
		} else if len(pgIDs) == 1 {
			if u, errUnit := postgres.FuncLoadUser(ctx, pgIDs[0], "", "", ""); errUnit == nil && u.ID > 0 {
				found[u.ID] = u
				l2Items = []redis.EnqueueItem{{
					ID:           u.ID,
					PartitionKey: 0,
					Entity:       redis.EntityUser,
					Action:       redis.ActionUpdate,
					Data:         u,
					Target:       redis.TargetMongo,
				}}
			}
		} else {
			const maxWorkers = 8
			workers := min(len(pgIDs), maxWorkers)
			var (
				wg   sync.WaitGroup
				mu   sync.Mutex
				jobs = make(chan int64, len(pgIDs))
			)
			l2Items = make([]redis.EnqueueItem, 0, len(pgIDs))
			for _, uid := range pgIDs {
				jobs <- uid
			}
			close(jobs)

			wg.Add(workers)
			for w := 0; w < workers; w++ {
				go func() {
					defer wg.Done()
					for uid := range jobs {
						u, errUnit := postgres.FuncLoadUser(ctx, uid, "", "", "")
						if errUnit != nil || u.ID == 0 {
							continue
						}
						mu.Lock()
						found[u.ID] = u
						l2Items = append(l2Items, redis.EnqueueItem{
							ID:           u.ID,
							PartitionKey: 0,
							Entity:       redis.EntityUser,
							Action:       redis.ActionUpdate,
							Data:         u,
							Target:       redis.TargetMongo,
						})
						mu.Unlock()
					}
				}()
			}
			wg.Wait()
		}

		if len(l2Items) > 0 {
			go func(items []redis.EnqueueItem) {
				bgCtx := numan_log.DetachContext(ctx)
				if errQueue := redis.EnqueueDBBatch(bgCtx, items); errQueue != nil {
					numan_log.Warn(bgCtx).Err(errQueue).Dep(numan_log.DepRedis).Count(len(items)).Action(numan_log.ActionHydrate).Msg("user_auth_batch_l2_heal_enqueue_failed")
				}
			}(l2Items)
		}
	}

	if hydrateL1 && len(found) > 0 && redis.UsersAuth != nil && redis.UsersAuth.IsReady() {
		l1Heal := make(map[int64]any, len(found))
		for uid, u := range found {
			l1Heal[uid] = u
		}
		if errSet := redis.UsersAuth.SetMany(ctx, l1Heal); errSet != nil {
			numan_log.Warn(ctx).Err(errSet).Dep(numan_log.DepRedis).Action(numan_log.ActionHydrate).Msg("user_auth_batch_l1_hydrate_failed")
		}
	}

	return found
}
