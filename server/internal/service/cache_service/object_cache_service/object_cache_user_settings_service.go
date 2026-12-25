package object_cache_service

import (
	"context"
	"net/http"
	"sync"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/user_settings_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/mongo"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// normalizeUserSettings assainit les réglages historiques (ex: ancien mode visibilité privée 3).
func normalizeUserSettings(s *user_settings_models.UserSettingsPayload) {
	if s.Privacy.PostVisibilityDefault < variables.PostVisibilityAll || s.Privacy.PostVisibilityDefault > variables.PostVisibilityFriend {
		s.Privacy.PostVisibilityDefault = variables.PostVisibilityFriend
	}
}

// ############################################################################
// # SERVICE : OBJECT CACHE (PARAMÈTRES UTILISATEUR LFU)
// ############################################################################

// getUserSettings lit uniquement depuis la RAM L1 (O(1)).
func getUserSettings(ctx context.Context, userID int64) (user_settings_models.UserSettingsPayload, error) {
	var userSettingsPayload user_settings_models.UserSettingsPayload

	// On utilise l'ID de l'utilisateur comme clé car c'est une relation 1-to-1 stricte
	errRedis := redis.UserSettings.GetObjectInt64(ctx, userID, &userSettingsPayload)
	if errRedis != nil {
		if numan_error.Is(errRedis, redis.ErrNotFound) {
			return user_settings_models.UserSettingsPayload{}, numan_error.NewNotFound(numan_error.CodeNotFound, "Paramètres utilisateur introuvables dans le cache.", errRedis)
		}
		return user_settings_models.UserSettingsPayload{}, numan_error.NewAppError(http.StatusInternalServerError, numan_error.CodeCacheError, "Impossible de récupérer les paramètres utilisateur depuis l'Object Cache.", errRedis)
	}

	return userSettingsPayload, nil
}

// SetUserSettings sauvegarde l'objet de paramètres en RAM L1.
func SetUserSettings(ctx context.Context, userSettingsPayload user_settings_models.UserSettingsPayload) error {
	errRedis := redis.UserSettings.SetObjectInt64(ctx, userSettingsPayload.UserID, userSettingsPayload)
	if errRedis != nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible de sauvegarder les paramètres utilisateur dans l'Object Cache.",
			errRedis,
		)
	}
	return nil
}

// GetUserSettingsCascade tente le L1, puis le L2 (Mongo), puis le L3 (Postgres), et réhydrate la RAM.
func GetUserSettingsCascade(ctx context.Context, userID int64) (user_settings_models.UserSettingsPayload, error) {

	// ── ÉTAPE 1 : TENTATIVE L1 (REDIS RAM) ──────────────────────────────────
	cachedSettings, errL1 := getUserSettings(ctx, userID)
	if errL1 == nil && cachedSettings.ID != 0 {
		normalizeUserSettings(&cachedSettings)
		return cachedSettings, nil
	} else if errL1 != nil && !numan_error.Is(errL1, redis.ErrNotFound) {
		numan_log.Warn(ctx).Err(errL1).Dep(numan_log.DepRedis).TargetUserID(userID).Msg("user_settings_l1_read_failed")
	}

	// ── ÉTAPE 2 : TENTATIVE L2 (MONGODB WARM STORAGE) ────────────────────────
	if mongoSettings, found, errMongo := mongo.MongoGetUserSettings(ctx, userID); errMongo != nil {
		numan_log.Warn(ctx).Err(errMongo).Dep(numan_log.DepMongo).TargetUserID(userID).Msg("user_settings_l2_read_failed")
	} else if found {
		normalizeUserSettings(&mongoSettings)
		if errSet := SetUserSettings(ctx, mongoSettings); errSet != nil {
			numan_log.Warn(ctx).Err(errSet).Dep(numan_log.DepRedis).TargetUserID(userID).Action(numan_log.ActionHydrate).Msg("user_settings_l1_rehydration_from_l2_failed")
		}
		return mongoSettings, nil
	} else if mongo.UserSettings == nil || mongo.UserSettings.DB == nil {
		var mongoSettingsPayload user_settings_models.UserSettingsPayload
		mongoDocumentsList, errLegacy := mongo.UserSettings.Get(map[string]any{"user_id": userID}, nil)
		if errLegacy != nil {
			numan_log.Warn(ctx).Err(errLegacy).Dep(numan_log.DepMongo).TargetUserID(userID).Msg("user_settings_l2_read_failed")
		} else if len(mongoDocumentsList) > 0 {
			if errStruct := pkg.ToStruct(mongoDocumentsList[0], &mongoSettingsPayload); errStruct == nil {
				normalizeUserSettings(&mongoSettingsPayload)
				if errSet := SetUserSettings(ctx, mongoSettingsPayload); errSet != nil {
					numan_log.Warn(ctx).Err(errSet).Dep(numan_log.DepRedis).TargetUserID(userID).Action(numan_log.ActionHydrate).Msg("user_settings_l1_rehydration_from_l2_failed")
				}
				return mongoSettingsPayload, nil
			}
			numan_log.Warn(ctx).Err(numan_error.New("user_settings_l2_decode_failed")).Dep(numan_log.DepMongo).TargetUserID(userID).Msg("user_settings_l2_decode_failed")
		}
	}

	// ── ÉTAPE 3 : TENTATIVE L3 (POSTGRESQL COLD STORAGE) ────────────────────
	postgresSettings, errPg := postgres.FuncLoadUserSettings(ctx, userID)
	if errPg != nil {
		// Error already wrapped by FuncLoadUserSettings; propagate it without wrapping again.
		return user_settings_models.UserSettingsPayload{}, errPg
	}

	if postgresSettings.ID != 0 {
		normalizeUserSettings(&postgresSettings)

		// A. Réhydratation L1 (Redis - Immédiate en RAM)
		if errSet := SetUserSettings(ctx, postgresSettings); errSet != nil {
			numan_log.Warn(ctx).Err(errSet).Dep(numan_log.DepRedis).TargetUserID(userID).Action(numan_log.ActionHydrate).Msg("user_settings_l1_rehydration_from_l3_failed")
		}

		// B. Réhydratation L2 (Mongo - Asynchrone via les workers de la file d'attente)
		go func(payloadToSync user_settings_models.UserSettingsPayload) {
			backgroundCtx := numan_log.DetachContext(ctx) // Contexte détaché de la requête HTTP
			if err := redis.EnqueueDB(backgroundCtx, payloadToSync.ID, payloadToSync.UserID, redis.EntityUserSettings, redis.ActionUpdate, payloadToSync, redis.TargetMongo); err != nil {
				numan_log.Error(backgroundCtx).Err(err).Dep(numan_log.DepRedis).Entity("user_settings", payloadToSync.ID).TargetUserID(payloadToSync.UserID).Action(numan_log.ActionSync).Msg("user_settings_l2_enqueue_failed")
			}
		}(postgresSettings)

		return postgresSettings, nil
	}

	return user_settings_models.UserSettingsPayload{}, numan_error.NewNotFound(numan_error.CodeNotFound, "Paramètres utilisateur introuvables.", nil)
}

// GetUserSettingsBatch charge un lot de paramètres utilisateur en cascade :
// L1 MGET -> L2 MongoDB ($in, BSON direct) -> L3 PostgreSQL (parallélisme borné),
// avec réhydratation L1 batchée et auto-guérison L2 asynchrone batchée.
func GetUserSettingsBatch(ctx context.Context, userIDs []int64) []user_settings_models.UserSettingsPayload {
	n := len(userIDs)
	if n == 0 {
		return nil
	}
	if n == 1 {
		s, _ := GetUserSettingsCascade(ctx, userIDs[0])
		return []user_settings_models.UserSettingsPayload{s}
	}

	results := make([]user_settings_models.UserSettingsPayload, n)
	loaded := make([]bool, n)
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

	assignByID := func(s user_settings_models.UserSettingsPayload) {
		if idx, ok := firstIdxByID[s.UserID]; ok {
			results[idx] = s
			loaded[idx] = true
			if dups := dupIdxByID[s.UserID]; len(dups) > 0 {
				for _, di := range dups {
					results[di] = s
					loaded[di] = true
				}
			}
		}
	}

	// 1. L1 MGET
	mgetOK := false
	if redis.UserSettings != nil && redis.UserSettings.IsReady() {
		if raws, found, errMGet := redis.UserSettings.MGetInt64Strings(ctx, userIDs); errMGet == nil {
			mgetOK = true
			for i, uid := range userIDs {
				if uid <= 0 {
					continue
				}
				if found[i] {
					if errUn := redis.UnmarshalMsgPackString(raws[i], &results[i]); errUn == nil && results[i].ID != 0 {
						normalizeUserSettings(&results[i])
						loaded[i] = true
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
		return results
	}

	l1Heal := make(map[int64]any, len(uniqueIDs))
	var pgIDs []int64

	// 2. L2 MongoDB ($in, BSON direct)
	if mongoList, errMongo := mongo.MongoLoadUserSettingsByUserIDs(ctx, uniqueIDs); errMongo == nil && len(mongoList) > 0 {
		for _, ms := range mongoList {
			normalizeUserSettings(&ms)
			l1Heal[ms.UserID] = ms
			assignByID(ms)
		}
	}
	for _, uid := range uniqueIDs {
		if !loaded[firstIdxByID[uid]] {
			pgIDs = append(pgIDs, uid)
		}
	}

	// 3. L3 PostgreSQL (1 seule requête batch ANY($1), avec fallback unitaire en cas d'erreur de fake)
	if len(pgIDs) > 0 {
		var l2Items []redis.EnqueueItem
		if pgList, errPg := postgres.FuncLoadUserSettingsByUserIDs(ctx, pgIDs); errPg == nil {
			l2Items = make([]redis.EnqueueItem, 0, len(pgList))
			for _, pgSettings := range pgList {
				if pgSettings.ID == 0 {
					continue
				}
				normalizeUserSettings(&pgSettings)
				l1Heal[pgSettings.UserID] = pgSettings
				assignByID(pgSettings)
				l2Items = append(l2Items, redis.EnqueueItem{
					ID:           pgSettings.ID,
					PartitionKey: pgSettings.UserID,
					Entity:       redis.EntityUserSettings,
					Action:       redis.ActionUpdate,
					Data:         pgSettings,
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
						pgSettings, errUnit := postgres.FuncLoadUserSettings(ctx, uid)
						if errUnit != nil || pgSettings.ID == 0 {
							continue
						}
						normalizeUserSettings(&pgSettings)
						mu.Lock()
						l1Heal[pgSettings.UserID] = pgSettings
						assignByID(pgSettings)
						l2Items = append(l2Items, redis.EnqueueItem{
							ID:           pgSettings.ID,
							PartitionKey: pgSettings.UserID,
							Entity:       redis.EntityUserSettings,
							Action:       redis.ActionUpdate,
							Data:         pgSettings,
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
				if err := redis.EnqueueDBBatch(bgCtx, items); err != nil {
					numan_log.Error(bgCtx).Err(err).Dep(numan_log.DepRedis).Count(len(items)).Action(numan_log.ActionSync).Msg("user_settings_batch_l2_enqueue_failed")
				}
			}(l2Items)
		}
	}

	if len(l1Heal) > 0 && redis.UserSettings != nil && redis.UserSettings.IsReady() {
		if errSet := redis.UserSettings.SetMany(ctx, l1Heal); errSet != nil {
			numan_log.Warn(ctx).Err(errSet).Dep(numan_log.DepRedis).Action(numan_log.ActionHydrate).Msg("user_settings_batch_l1_rehydration_failed")
		}
	}

	return results
}
