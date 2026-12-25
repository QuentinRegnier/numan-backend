package telemetry_service

import (
	"context"
	"math"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/post_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/telemetry_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/algorithm_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// ############################################################################
// # SERVICE : SYNCHRONISATION DE LA TÉLÉMÉTRIE & TRUST SCORE (EDGE TO CLOUD)
// ############################################################################

// ProcessSyncTelemetry orchestre la synchronisation bidirectionnelle du vecteur
// comportemental, du Trust Score (ConfidenceScore serveur) et l'envoi asynchrone des Analytics aux Workers.
func ProcessSyncTelemetry(ctx context.Context, callerID int64, input telemetry_models.SyncTelemetryInput) (telemetry_models.SyncTelemetryOutput, error) {
	if callerID <= 0 {
		return telemetry_models.SyncTelemetryOutput{}, numan_error.NewUnauthorized(numan_error.CodeUserIsNotIdentified, "Utilisateur non identifié.", nil)
	}
	if err := input.Validate(); err != nil {
		// Error already wrapped by SyncTelemetryInput.Validate; propagate it without wrapping again.
		return telemetry_models.SyncTelemetryOutput{}, err
	}

	// Résolution en O(1) RAM du Trust Score faisant autorité côté serveur
	authoritativeTrustScore := variables.TrustScoreInitial
	if callerLite, errLite := cache_service.GetUserLite(ctx, callerID); errLite == nil && callerLite.TrustScore > 0 {
		authoritativeTrustScore = callerLite.TrustScore
	}

	// Enregistrement dans la file de Warm-up L1 (prochaine vérification dans 20 min)
	if errSchedule := redis.FeedSchedule.ZAdd(ctx, "global", float64(domain.NowMillis()+1200000), callerID); errSchedule != nil {
		numan_log.Warn(ctx).Err(errSchedule).Dep(numan_log.DepRedis).Msg("telemetry_feed_warmup_schedule_failed")
	}

	syncOutput := telemetry_models.SyncTelemetryOutput{
		NeedUpdate:       false,
		Status:           "accepted",
		ServerTrustScore: authoritativeTrustScore,
		TrustTier:        computeTrustTier(authoritativeTrustScore),
	}

	// Si le score de confiance connu par le client diffère du Trust Score serveur, on signale une mise à jour requise
	if math.Abs(input.Payload.Meta.ConfidenceScore-authoritativeTrustScore) > 0.0001 {
		syncOutput.NeedUpdate = true
	}

	// ── ÉTAPE 1 : EXTRACTION DES TIMESTAMPS DE VERSIONNING ──────────────────
	clientTelemetryTimestamp := input.Payload.Meta.ClientUpdatedAt
	profile, errProfile := cache_service.GetTelemetryProfileWithTrustScore(ctx, callerID, authoritativeTrustScore)
	if errProfile != nil {
		if appErr, ok := numan_error.AsAppError(errProfile); !ok || appErr.Code != numan_error.CodeTelemetrySyncRequired {
			numan_log.Warn(ctx).Err(errProfile).Dep(numan_log.DepRedis).Msg("telemetry_profile_read_failed")
		}
	}
	serverTelemetryTimestamp := profile.TimestampMs

	// Chargement unique de UserSettings (L1 -> L2 -> L3) réutilisé pour :
	// - la langue principale (Cold Start & adaptation multi-langues)
	// - la sauvegarde Write-Behind en étapes 2 et 3 (un seul SetUserSettings + EnqueueDB)
	userSettingsPayload, errSettings := object_cache_service.GetUserSettingsCascade(ctx, callerID)
	hasUserSettings := errSettings == nil && userSettingsPayload.ID != 0
	primaryLang := variables.DefaultContentLanguage
	if errSettings == nil && variables.IsSupportedLanguage(userSettingsPayload.DisplayAndContent.Language) {
		primaryLang = userSettingsPayload.DisplayAndContent.Language
	}
	normPrimaryLang := variables.NormalizeLangForCache(primaryLang)
	userSettingsDirty := false
	userSettingsLogMsg := "telemetry_vector_enqueue_failed"

	// ── ÉTAPE 2 : RÉSOLUTION DES CONFLITS (VECTEUR ET TAGS LSH) ─────────────
	if clientTelemetryTimestamp >= serverTelemetryTimestamp {
		// -> LE CLIENT EST L'AUTORITÉ POUR LE VECTEUR (Mais le serveur reste l'autorité pour ConfidenceScore / TrustScore)
		if len(input.Payload.Vector.Values) == variables.VectorDimTotal {
			oldVectorValues := profile.Vector
			if len(oldVectorValues) > 0 {
				// Invalidation ciblée si les clusters sémantiques changent radicalement
				algorithm_service.InvalidatePersonalizedFeedCache(ctx, callerID, oldVectorValues, input.Payload.Vector.Values)
			}

			langWeights := profile.LangWeights
			if len(langWeights) == 0 {
				// Cold Start : 90% sur la langue principale, 10% répartis sur toutes les autres langues supportées
				langWeights = InitDefaultLangWeights(primaryLang)
			}

			newProfile := lite_models.TelemetryProfileLite{
				Vector:          input.Payload.Vector.Values,
				TopTags:         input.Payload.TopTags,
				ConfidenceScore: authoritativeTrustScore,
				TimestampMs:     clientTelemetryTimestamp,
				LangWeights:     langWeights,
			}
			if err := newProfile.Validate(); err != nil {
				// Error already wrapped by TelemetryProfileLite.Validate; propagate it without wrapping again.
				return telemetry_models.SyncTelemetryOutput{}, err
			}
			if errSetProfile := cache_service.SetTelemetryProfile(ctx, callerID, newProfile); errSetProfile != nil {
				numan_log.Warn(ctx).Err(errSetProfile).Dep(numan_log.DepRedis).Msg("telemetry_profile_cache_set_failed")
			}
			profile = newProfile
		}

		// SAUVEGARDE ASYNCHRONE DE L'ADN (EDGE-TO-CLOUD BACKUP)
		if hasUserSettings {
			// Injection de l'ADN algorithmique sur l'objet
			userSettingsPayload.TelemetryVector = input.Payload.Vector.Values
			userSettingsPayload.TelemetryTags = input.Payload.TopTags
			userSettingsPayload.TelemetryTimestamp = clientTelemetryTimestamp
			if len(profile.LangWeights) > 0 {
				userSettingsPayload.TelemetryLangWeights = profile.LangWeights
			} else if len(userSettingsPayload.TelemetryLangWeights) == 0 {
				userSettingsPayload.TelemetryLangWeights = InitDefaultLangWeights(primaryLang)
			}
			userSettingsPayload.UpdatedAt = domain.NowMillis()

			if err := userSettingsPayload.Validate(); err != nil {
				// Error already wrapped by UserSettingsPayload.Validate; propagate it without wrapping again.
				return telemetry_models.SyncTelemetryOutput{}, err
			}
			userSettingsDirty = true
		} else {
			numan_log.Warn(ctx).Err(errSettings).Msg("telemetry_settings_load_failed")
		}

	} else {
		// -> LE SERVEUR EST L'AUTORITÉ (Le client a du retard, il doit se mettre à jour)

		syncOutput.NeedUpdate = true
		syncOutput.Status = "server_newer"
		syncOutput.ServerUpdated = serverTelemetryTimestamp

		syncOutput.ServerVector = profile.Vector
		syncOutput.ServerTags = profile.TopTags
	}

	// ── ÉTAPE 3 : THUNDERING HERD PROTECTOR (BATCH MGET + PIPELINE) ─────────
	langWeightsChanged := false
	langWeightsCloned := false

	// Pré-chargement unique de tous les posts distincts du batch via 1 seul MGET Redis (0 N+1)
	var postsByID map[int64]post_models.PostPayload
	var enqueueItems []redis.EnqueueItem
	var updatedPostIDs []int64
	var updatedPostSeen map[int64]struct{}

	if len(input.Payload.Telemetry) > 0 {
		seenIDs := make(map[int64]struct{}, len(input.Payload.Telemetry))
		uniquePostIDs := make([]int64, 0, len(input.Payload.Telemetry))
		for _, ev := range input.Payload.Telemetry {
			if _, ok := seenIDs[ev.PostID]; !ok {
				seenIDs[ev.PostID] = struct{}{}
				uniquePostIDs = append(uniquePostIDs, ev.PostID)
			}
		}
		if loaded, errBatch := object_cache_service.GetPostsFromObjectCacheBatch(ctx, uniquePostIDs); errBatch == nil {
			postsByID = loaded
		} else {
			postsByID = make(map[int64]post_models.PostPayload)
		}
		enqueueItems = make([]redis.EnqueueItem, 0, len(input.Payload.Telemetry)+1)
		updatedPostSeen = make(map[int64]struct{}, len(uniquePostIDs))
		updatedPostIDs = make([]int64, 0, len(uniquePostIDs))
	}

	cloneLangWeights := func() {
		if langWeightsCloned {
			return
		}
		if len(profile.LangWeights) == 0 {
			profile.LangWeights = InitDefaultLangWeights(normPrimaryLang)
		} else {
			cloned := make(map[int]float64, len(profile.LangWeights)+1)
			for k, v := range profile.LangWeights {
				if variables.IsSupportedLanguage(k) && v > 0 {
					cloned[k] = v
				}
			}
			profile.LangWeights = cloned
		}
		langWeightsCloned = true
	}

	// Traitement du batch des logs de lecture (Dwell time, Clicks, etc.) en mémoire
	for _, telemetryEvent := range input.Payload.Telemetry {
		isGhostScroll := telemetryEvent.DwellTimeMs < variables.MaxGhostScrollTime && !telemetryEvent.IsClicked && !telemetryEvent.ProfileVisit && !telemetryEvent.DeepScroll
		isCognitive := telemetryEvent.DwellTimeMs >= variables.MinCognitiveReadTime || telemetryEvent.IsClicked || telemetryEvent.DeepScroll || telemetryEvent.ProfileVisit

		// A. Filtre Anti-Bruit (Ghost Scroll) : Si < 500ms sans interaction, léger malus langue secondaire puis ignore
		if isGhostScroll {
			if targetPostPayload, exists := postsByID[telemetryEvent.PostID]; exists && variables.IsSupportedLanguage(targetPostPayload.Lang) && targetPostPayload.Lang != primaryLang {
				cloneLangWeights()
				profile.LangWeights = applyLangWeightEventInPlace(profile.LangWeights, normPrimaryLang, targetPostPayload.Lang, false, true)
				langWeightsChanged = true
			}
			continue
		}

		// B. Détection Qualitative de la Vue (Action ou > 1.5s de lecture cognitive)
		if isCognitive {
			if targetPostPayload, exists := postsByID[telemetryEvent.PostID]; exists {
				targetPostPayload.ViewCount += 1
				postsByID[telemetryEvent.PostID] = targetPostPayload
				if _, already := updatedPostSeen[telemetryEvent.PostID]; !already {
					updatedPostSeen[telemetryEvent.PostID] = struct{}{}
					updatedPostIDs = append(updatedPostIDs, telemetryEvent.PostID)
				}

				// Apprentissage adaptatif de la jauge linguistique (+alpha sur la langue lue)
				if variables.IsSupportedLanguage(targetPostPayload.Lang) {
					cloneLangWeights()
					profile.LangWeights = applyLangWeightEventInPlace(profile.LangWeights, normPrimaryLang, targetPostPayload.Lang, true, false)
					langWeightsChanged = true
				}
			}
		}

		// C. Accumulateur Write-Behind SQL (envoyé en un seul pipeline via EnqueueDBBatch)
		enqueueItems = append(enqueueItems, redis.EnqueueItem{
			ID:           telemetryEvent.PostID,
			PartitionKey: callerID,
			Entity:       redis.EntityTelemetry,
			Action:       redis.ActionCreate,
			Data:         telemetryEvent,
			Target:       redis.TargetAll,
		})
	}

	// Écriture groupée des posts mis à jour (1 seul pipeline SetMany) + réévaluation groupée (1 GetUsersLiteBatch + 1 ZAddWithCapBatch)
	if len(updatedPostIDs) > 0 {
		updatedPosts := make([]post_models.PostPayload, 0, len(updatedPostIDs))
		for _, pid := range updatedPostIDs {
			updatedPosts = append(updatedPosts, postsByID[pid])
		}
		if errSetPosts := object_cache_service.SetPostsInObjectCacheBatch(ctx, updatedPosts); errSetPosts != nil {
			numan_log.Warn(ctx).Err(errSetPosts).Dep(numan_log.DepRedis).Msg("telemetry_post_views_cache_update_failed")
		}
		cache_service.EvaluatePostsAfterViewBatch(ctx, updatedPosts)
	}

	if langWeightsChanged && len(profile.LangWeights) > 0 {
		if errSetProfile := cache_service.SetTelemetryProfile(ctx, callerID, profile); errSetProfile != nil {
			numan_log.Warn(ctx).Err(errSetProfile).Dep(numan_log.DepRedis).Msg("telemetry_lang_weights_cache_set_failed")
		}
		if hasUserSettings {
			userSettingsPayload.TelemetryLangWeights = profile.LangWeights
			userSettingsPayload.UpdatedAt = domain.NowMillis()
			if !userSettingsDirty {
				userSettingsLogMsg = "telemetry_lang_weights_enqueue_failed"
			}
			if errVal := userSettingsPayload.Validate(); errVal == nil {
				userSettingsDirty = true
			}
		}
	}

	// Persistance fusionnée L1 Object Cache + Write-Behind L2 MongoDB / L3 PostgreSQL (un seul EnqueueDBBatch)
	if userSettingsDirty {
		if errSetSettings := object_cache_service.SetUserSettings(ctx, userSettingsPayload); errSetSettings != nil {
			numan_log.Warn(ctx).Err(errSetSettings).Dep(numan_log.DepRedis).Msg("telemetry_settings_cache_set_failed")
		}
		if errQueue := redis.EnqueueDB(ctx, userSettingsPayload.ID, callerID, redis.EntityUserSettings, redis.ActionUpdate, userSettingsPayload, redis.TargetAll); errQueue != nil {
			numan_log.Error(ctx).Err(errQueue).Dep(numan_log.DepRedis).Action(numan_log.ActionUpdate).Msg(userSettingsLogMsg)
			// Non bloquant : la donnée est saine en RAM, le Worker tentera de survivre.
		}
	}

	if len(enqueueItems) > 0 {
		if errTelemetryQueue := redis.EnqueueDBBatch(ctx, enqueueItems); errTelemetryQueue != nil {
			logEvt := numan_log.Error(ctx).Err(errTelemetryQueue).Dep(numan_log.DepRedis).Action(numan_log.ActionCreate)
			if len(enqueueItems) == 1 {
				logEvt = logEvt.PostID(enqueueItems[0].ID)
			} else {
				logEvt = logEvt.Int("batch_size", len(enqueueItems))
			}
			logEvt.Msg("telemetry_event_enqueue_failed")
			// Error already wrapped by redis.EnqueueDBBatch; propagate it without wrapping again.
			return syncOutput, errTelemetryQueue
		}
	}

	return syncOutput, nil
}
