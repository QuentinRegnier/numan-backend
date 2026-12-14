package telemetry_service

import (
	"context"
	"math"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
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
	profile, errProfile := cache_service.GetTelemetryProfile(ctx, callerID)
	if errProfile != nil {
		if appErr, ok := numan_error.AsAppError(errProfile); !ok || appErr.Code != numan_error.CodeTelemetrySyncRequired {
			numan_log.Warn(ctx).Err(errProfile).Dep(numan_log.DepRedis).Msg("telemetry_profile_read_failed")
		}
	}
	serverTelemetryTimestamp := profile.TimestampMs

	// Résolution de la langue principale (pour l'initialisation Cold Start et l'adaptation multi-langues)
	primaryLang := variables.DefaultContentLanguage
	if settings, errSettings := object_cache_service.GetUserSettingsCascade(ctx, callerID); errSettings == nil && variables.IsSupportedLanguage(settings.DisplayAndContent.Language) {
		primaryLang = settings.DisplayAndContent.Language
	}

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
		// On charge l'objet complet `UserSettings` pour ne pas écraser la confidentialité (L1)
		userSettingsPayload, errSettings := object_cache_service.GetUserSettingsCascade(ctx, callerID)

		if errSettings == nil && userSettingsPayload.ID != 0 {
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

			// 1. Écrasement synchronisé de l'Object Cache LFU (L1)
			if errSetSettings := object_cache_service.SetUserSettings(ctx, userSettingsPayload); errSetSettings != nil {
				numan_log.Warn(ctx).Err(errSetSettings).Dep(numan_log.DepRedis).Msg("telemetry_settings_cache_set_failed")
			}

			// 2. Délégation Write-Behind via Workers (PartitionKey = UserID pour le sharding)
			errQueue := redis.EnqueueDB(ctx, userSettingsPayload.ID, callerID, redis.EntityUserSettings, redis.ActionUpdate, userSettingsPayload, redis.TargetAll)
			if errQueue != nil {
				numan_log.Error(ctx).Err(errQueue).Dep(numan_log.DepRedis).Action(numan_log.ActionUpdate).Msg("telemetry_vector_enqueue_failed")
				// Non bloquant : la donnée est saine en RAM, le Worker tentera de survivre.
			}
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

	// ── ÉTAPE 3 : THUNDERING HERD PROTECTOR (RÉCEPTION ASYNCHRONE) ──────────
	langWeightsChanged := false

	// Traitement du batch des logs de lecture (Dwell time, Clicks, etc.)
	for _, telemetryEvent := range input.Payload.Telemetry {
		isGhostScroll := telemetryEvent.DwellTimeMs < variables.MaxGhostScrollTime && !telemetryEvent.IsClicked && !telemetryEvent.ProfileVisit && !telemetryEvent.DeepScroll
		isCognitive := telemetryEvent.DwellTimeMs >= variables.MinCognitiveReadTime || telemetryEvent.IsClicked || telemetryEvent.DeepScroll || telemetryEvent.ProfileVisit

		// A. Filtre Anti-Bruit (Ghost Scroll) : Si < 500ms sans interaction, léger malus langue secondaire puis ignore
		if isGhostScroll {
			if targetPostPayload, errCache := object_cache_service.GetPostFromObjectCache(ctx, telemetryEvent.PostID); errCache == nil && variables.IsSupportedLanguage(targetPostPayload.Lang) && targetPostPayload.Lang != primaryLang {
				profile.LangWeights = UpdateLangWeightsFromEvent(profile.LangWeights, primaryLang, targetPostPayload.Lang, false, true)
				langWeightsChanged = true
			}
			continue
		}

		// B. Détection Qualitative de la Vue (Action ou > 1.5s de lecture cognitive)
		if isCognitive {
			// MISE À JOUR SYNCHRONE DU CACHE L1 (Temps Réel)
			if targetPostPayload, errCache := object_cache_service.GetPostFromObjectCache(ctx, telemetryEvent.PostID); errCache == nil {
				targetPostPayload.ViewCount += 1
				if errSetPost := object_cache_service.SetPostInObjectCache(ctx, targetPostPayload); errSetPost != nil {
					numan_log.Warn(ctx).Err(errSetPost).Dep(numan_log.DepRedis).PostID(telemetryEvent.PostID).Msg("telemetry_post_views_cache_update_failed")
				}

				// Apprentissage adaptatif de la jauge linguistique (+alpha sur la langue lue)
				if variables.IsSupportedLanguage(targetPostPayload.Lang) {
					profile.LangWeights = UpdateLangWeightsFromEvent(profile.LangWeights, primaryLang, targetPostPayload.Lang, true, false)
					langWeightsChanged = true
				}

				// L'algorithme réévalue l'attractivité du post pour les autres utilisateurs
				cache_service.EvaluatePostAfterView(ctx, targetPostPayload)
			}
		}

		// C. Envoi à la file d'attente (Write-Behind SQL)
		// Les Workers mettront à jour `telemetry_dwell_sum`, `view_count`, etc.
		errTelemetryQueue := redis.EnqueueDB(ctx, telemetryEvent.PostID, callerID, redis.EntityTelemetry, redis.ActionCreate, telemetryEvent, redis.TargetAll)
		if errTelemetryQueue != nil {
			numan_log.Error(ctx).Err(errTelemetryQueue).Dep(numan_log.DepRedis).PostID(telemetryEvent.PostID).Action(numan_log.ActionCreate).Msg("telemetry_event_enqueue_failed")
			// Error already wrapped by redis.EnqueueDB; propagate it without wrapping again.
			return syncOutput, errTelemetryQueue
		}
	}

	if langWeightsChanged && len(profile.LangWeights) > 0 {
		if errSetProfile := cache_service.SetTelemetryProfile(ctx, callerID, profile); errSetProfile != nil {
			numan_log.Warn(ctx).Err(errSetProfile).Dep(numan_log.DepRedis).Msg("telemetry_lang_weights_cache_set_failed")
		}
		// Persistance L1 Object Cache + Write-Behind L2 MongoDB / L3 PostgreSQL
		if userSettingsPayload, errSettings := object_cache_service.GetUserSettingsCascade(ctx, callerID); errSettings == nil && userSettingsPayload.ID != 0 {
			userSettingsPayload.TelemetryLangWeights = profile.LangWeights
			userSettingsPayload.UpdatedAt = domain.NowMillis()
			if errVal := userSettingsPayload.Validate(); errVal == nil {
				if errSetSettings := object_cache_service.SetUserSettings(ctx, userSettingsPayload); errSetSettings != nil {
					numan_log.Warn(ctx).Err(errSetSettings).Dep(numan_log.DepRedis).Msg("telemetry_lang_weights_settings_cache_set_failed")
				}
				if errQueue := redis.EnqueueDB(ctx, userSettingsPayload.ID, callerID, redis.EntityUserSettings, redis.ActionUpdate, userSettingsPayload, redis.TargetAll); errQueue != nil {
					numan_log.Error(ctx).Err(errQueue).Dep(numan_log.DepRedis).Action(numan_log.ActionUpdate).Msg("telemetry_lang_weights_enqueue_failed")
				}
			}
		}
	}

	return syncOutput, nil
}
