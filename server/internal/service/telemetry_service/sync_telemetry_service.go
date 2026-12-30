package telemetry_service

import (
	"bytes"
	"context"
	"math"
	"strconv"
	"sync"

	json "github.com/goccy/go-json"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/post_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/telemetry_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/user_settings_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

const telemetryMaxPatchSlabCap = 1 << 20 // 1 MiB

var telemetryPostPatchBufPool = sync.Pool{
	New: func() any {
		return bytes.NewBuffer(make([]byte, 0, 64*1024))
	},
}

// ############################################################################
// # SERVICE : SYNCHRONISATION DE LA TÉLÉMÉTRIE & TRUST SCORE (EDGE TO CLOUD)
// ############################################################################

// ProcessSyncTelemetry orchestre la synchronisation bidirectionnelle du vecteur
// comportemental et du Trust Score (ConfidenceScore serveur) sur le chemin HTTP chaud,
// puis déporte l'évaluation des vues (patch L1 view_count, LangWeights, réévaluation MOST Cache
// et Write-Behind SQL/Mongo) vers le worker persistant WorkerQueueTelemetryViews (NL-5).
// Pipeline en 2 RTT Redis légers :
//   - RTT #1 : Bootstrap (UsersLite + TelemetryProfile + FeedSchedule + UserSettings, 0 Posts MGET)
//   - RTT #2 : Commit Core/Object (TelemetryProfile + UserSettings + InvalidateFeed + Enqueue UserSettings + RPUSH WorkerQueueTelemetryViews)
func ProcessSyncTelemetry(ctx context.Context, callerID int64, input telemetry_models.SyncTelemetryInput) (telemetry_models.SyncTelemetryOutput, error) {
	if callerID <= 0 {
		return telemetry_models.SyncTelemetryOutput{}, numan_error.NewUnauthorized(numan_error.CodeUserIsNotIdentified, "Utilisateur non identifié.", nil)
	}
	if err := input.Validate(); err != nil {
		// Error already wrapped by SyncTelemetryInput.Validate; propagate it without wrapping again.
		return telemetry_models.SyncTelemetryOutput{}, err
	}

	// ── RTT #1 : BOOTSTRAP PIPELINE (Core + Object fusionnés / parallèles, sans Posts MGET) ──
	boot := redis.FetchTelemetrySyncBootstrap(ctx, callerID, float64(domain.NowMillis()+1200000), nil)

	if boot.FeedScheduleErr != nil {
		numan_log.Warn(ctx).Err(boot.FeedScheduleErr).Dep(numan_log.DepRedis).Msg("telemetry_feed_warmup_schedule_failed")
	}

	// Résolution du Trust Score faisant autorité côté serveur (L1 déjà préchargé -> fallback cascade si miss)
	authoritativeTrustScore := variables.TrustScoreInitial
	if boot.UserLiteFound {
		var callerLite lite_models.UserLiteRequest
		if errDec := redis.UnmarshalMsgPackBytes(boot.UserLiteRaw, &callerLite); errDec == nil {
			if callerLite.TrustScore > 0 {
				authoritativeTrustScore = callerLite.TrustScore
			}
		} else if fallbackLite, errLite := cache_service.GetUserLite(ctx, callerID); errLite == nil && fallbackLite.TrustScore > 0 {
			authoritativeTrustScore = fallbackLite.TrustScore
		}
	} else if callerLite, errLite := cache_service.GetUserLite(ctx, callerID); errLite == nil && callerLite.TrustScore > 0 {
		authoritativeTrustScore = callerLite.TrustScore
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

	// ── ÉTAPE 1 : CHARGEMENT DÉDUPLIQUÉ UserSettings + TelemetryProfile ─────
	var userSettingsPayload user_settings_models.UserSettingsPayload
	var errSettings error
	hasUserSettings := false
	if boot.SettingsFound {
		if errDec := redis.UnmarshalMsgPackBytes(boot.SettingsRaw, &userSettingsPayload); errDec == nil && userSettingsPayload.ID != 0 {
			if userSettingsPayload.Privacy.PostVisibilityDefault < variables.PostVisibilityAll || userSettingsPayload.Privacy.PostVisibilityDefault > variables.PostVisibilityFriend {
				userSettingsPayload.Privacy.PostVisibilityDefault = variables.PostVisibilityFriend
			}
			hasUserSettings = true
		} else {
			userSettingsPayload, errSettings = object_cache_service.GetUserSettingsCascade(ctx, callerID)
			hasUserSettings = errSettings == nil && userSettingsPayload.ID != 0
		}
	} else {
		userSettingsPayload, errSettings = object_cache_service.GetUserSettingsCascade(ctx, callerID)
		hasUserSettings = errSettings == nil && userSettingsPayload.ID != 0
	}

	var profile lite_models.TelemetryProfileLite
	profileDirty := false
	profileLogMsg := "telemetry_profile_cache_set_failed"
	if boot.ProfileFound {
		if errDec := redis.UnmarshalMsgPackBytes(boot.ProfileRaw, &profile); errDec != nil {
			numan_log.Warn(ctx).Err(errDec).Dep(numan_log.DepRedis).Msg("telemetry_profile_read_failed")
			if hasUserSettings {
				profile = cache_service.BuildTelemetryProfileFromSettings(userSettingsPayload, authoritativeTrustScore)
				profileDirty = true
			}
		}
	} else {
		if boot.ProfileErr != nil {
			numan_log.Warn(ctx).Err(boot.ProfileErr).Dep(numan_log.DepRedis).Msg("telemetry_profile_read_failed")
		}
		// Déduplication L2/L3 : si TelemetryProfiles a manqué en L1, on dérive directement le profil
		// depuis le UserSettingsPayload déjà chargé (même table/collection user_settings, 0 requête Mongo/PG en double).
		if hasUserSettings {
			profile = cache_service.BuildTelemetryProfileFromSettings(userSettingsPayload, authoritativeTrustScore)
			if userSettingsPayload.TelemetryTimestamp > 0 || len(userSettingsPayload.TelemetryVector) > 0 {
				profileDirty = true
			}
		}
	}

	clientTelemetryTimestamp := input.Payload.Meta.ClientUpdatedAt
	serverTelemetryTimestamp := profile.TimestampMs

	primaryLang := variables.DefaultContentLanguage
	if hasUserSettings && variables.IsSupportedLanguage(userSettingsPayload.DisplayAndContent.Language) {
		primaryLang = userSettingsPayload.DisplayAndContent.Language
	}
	userSettingsDirty := false
	userSettingsLogMsg := "telemetry_vector_enqueue_failed"
	invalidateFeed := false

	// ── ÉTAPE 2 : RÉSOLUTION DES CONFLITS (VECTEUR ET TAGS LSH) ─────────────
	if clientTelemetryTimestamp >= serverTelemetryTimestamp {
		// -> LE CLIENT EST L'AUTORITÉ POUR LE VECTEUR (Mais le serveur reste l'autorité pour ConfidenceScore / TrustScore)
		if len(input.Payload.Vector.Values) == variables.VectorDimTotal {
			oldVectorValues := profile.Vector
			if len(oldVectorValues) == variables.VectorDimTotal {
				var sumOfSquares float64
				for i, newVelocity := range input.Payload.Vector.Values {
					diff := float64(newVelocity - oldVectorValues[i])
					sumOfSquares += diff * diff
				}
				if math.Sqrt(sumOfSquares) > variables.TDDDeltaInvalid {
					invalidateFeed = true
				}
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
			profile = newProfile
			profileDirty = true
		}

		// SAUVEGARDE ASYNCHRONE DE L'ADN (EDGE-TO-CLOUD BACKUP)
		if hasUserSettings {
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

	// Encodage unique de UserSettings (buffer poolé) si dirty
	var userSettingsBytes []byte
	var releaseUserSettingsBuf func()
	if userSettingsDirty {
		var errEnc error
		userSettingsBytes, releaseUserSettingsBuf, errEnc = redis.MarshalMsgPackPooledBytes(userSettingsPayload)
		if errEnc != nil {
			numan_log.Warn(ctx).Err(errEnc).Dep(numan_log.DepRedis).Msg("telemetry_settings_cache_set_failed")
			userSettingsBytes = nil
		} else {
			defer releaseUserSettingsBuf()
		}
	}

	// ── ÉTAPE 3 (NL-5) : DÉPORT ASYNCHRONE PERSISTANT DES VUES & RE-SCORING MOST ──
	// Les événements de vues ne changent jamais la réponse HTTP (NeedUpdate/ServerVector/TrustScore).
	// Ils sont poussés de manière atomique dans le même pipeline Core vers WorkerQueueTelemetryViews.
	var viewJobQueueKey string
	var viewJobPayload []byte
	if len(input.Payload.Telemetry) > 0 {
		job := telemetry_models.TelemetryViewJobPayload{
			CallerID:    callerID,
			PrimaryLang: primaryLang,
			Events:      input.Payload.Telemetry,
			QueuedAtMs:  domain.NowMillis(),
		}
		var errMarshal error
		viewJobPayload, errMarshal = json.Marshal(job)
		if errMarshal != nil {
			return syncOutput, numan_error.NewInternal(errMarshal)
		}
		viewJobQueueKey = variables.WorkerQueueTelemetryViews
	}

	// ── RTT #2 : COMMIT FINAL PIPELINÉ (Profile + UserSettings + InvalidateFeed + WorkerQueueTelemetryViews) ──
	commitReq := redis.TelemetryCommitRequest{
		CallerID:              callerID,
		SaveProfile:           profileDirty,
		Profile:               profile,
		SaveUserSettings:      userSettingsDirty && userSettingsBytes != nil,
		UserSettingsBytes:     userSettingsBytes,
		InvalidateFeed:        invalidateFeed,
		EnqueueUserSettings:   userSettingsDirty,
		UserSettingsEnqueueID: userSettingsPayload.ID,
		UserSettingsPayload:   userSettingsPayload,
		ViewJobQueueKey:       viewJobQueueKey,
		ViewJobPayload:        viewJobPayload,
	}

	commitRes := redis.ExecuteTelemetryCommit(ctx, commitReq)
	if commitRes.ProfileErr != nil {
		numan_log.Warn(ctx).Err(commitRes.ProfileErr).Dep(numan_log.DepRedis).Msg(profileLogMsg)
	}
	if commitRes.SettingsCacheErr != nil {
		numan_log.Warn(ctx).Err(commitRes.SettingsCacheErr).Dep(numan_log.DepRedis).Msg("telemetry_settings_cache_set_failed")
	}
	if commitRes.InvalidateFeedErr != nil {
		numan_log.Warn(ctx).Err(commitRes.InvalidateFeedErr).Dep(numan_log.DepRedis).Msg("personalized_feed_cache_invalidate_failed")
	}
	if commitRes.UserSettingsEnqueueErr != nil {
		numan_log.Error(ctx).Err(commitRes.UserSettingsEnqueueErr).Dep(numan_log.DepRedis).Action(numan_log.ActionUpdate).Msg(userSettingsLogMsg)
	}
	if commitRes.ViewJobQueueErr != nil {
		logEvt := numan_log.Error(ctx).Err(commitRes.ViewJobQueueErr).Dep(numan_log.DepRedis).Action(numan_log.ActionCreate)
		if len(input.Payload.Telemetry) == 1 {
			logEvt = logEvt.PostID(input.Payload.Telemetry[0].PostID)
		} else {
			logEvt = logEvt.Int("batch_size", len(input.Payload.Telemetry))
		}
		logEvt.Msg("telemetry_event_enqueue_failed")
		return syncOutput, commitRes.ViewJobQueueErr
	}

	return syncOutput, nil
}

// ProcessTelemetryViewJob exécute hors du chemin HTTP chaud (depuis telemetry_view_worker)
// l'intégralité du traitement analytique et de réévaluation MOST Cache d'un lot de vues :
//   - Chargement batch des Posts L1 + TelemetryProfile + UserSettings (1 RTT)
//   - Filtrage anti-bruit (ghost scroll), mise à jour LangWeights, incrément cognitif view_count
//   - Patch MsgPack en place des Posts L1 + préchargement AuthorPostWindows / HashtagCanon / UsersLite
//   - Recalcul & commit MOST Cache ZSET + promotions hashtags + enfilage Write-Behind SQL/Mongo
func ProcessTelemetryViewJob(ctx context.Context, job telemetry_models.TelemetryViewJobPayload) error {
	if err := job.Validate(); err != nil {
		return err
	}
	if len(job.Events) == 0 {
		return nil
	}

	callerID := job.CallerID
	primaryLang := job.PrimaryLang
	if !variables.IsSupportedLanguage(primaryLang) {
		primaryLang = variables.DefaultContentLanguage
	}
	normPrimaryLang := variables.NormalizeLangForCache(primaryLang)

	// Déduplication unique des PostIDs du lot
	postIdxByID := make(map[int64]int, len(job.Events))
	uniquePostIDs := make([]int64, 0, len(job.Events))
	for i := range job.Events {
		pid := job.Events[i].PostID
		if _, ok := postIdxByID[pid]; !ok {
			postIdxByID[pid] = len(uniquePostIDs)
			uniquePostIDs = append(uniquePostIDs, pid)
		}
	}

	// ── RTT #1 : BOOTSTRAP WORKER (Posts MGET + TelemetryProfile + UserSettings) ──
	boot := redis.FetchTelemetryViewJobBootstrap(ctx, callerID, uniquePostIDs)

	var userSettingsPayload user_settings_models.UserSettingsPayload
	hasUserSettings := false
	if boot.SettingsFound {
		if errDec := redis.UnmarshalMsgPackBytes(boot.SettingsRaw, &userSettingsPayload); errDec == nil && userSettingsPayload.ID != 0 {
			if userSettingsPayload.Privacy.PostVisibilityDefault < variables.PostVisibilityAll || userSettingsPayload.Privacy.PostVisibilityDefault > variables.PostVisibilityFriend {
				userSettingsPayload.Privacy.PostVisibilityDefault = variables.PostVisibilityFriend
			}
			hasUserSettings = true
		}
	}
	if !hasUserSettings {
		if loaded, errSettings := object_cache_service.GetUserSettingsCascade(ctx, callerID); errSettings == nil && loaded.ID != 0 {
			userSettingsPayload = loaded
			hasUserSettings = true
		}
	}
	if hasUserSettings && variables.IsSupportedLanguage(userSettingsPayload.DisplayAndContent.Language) {
		primaryLang = userSettingsPayload.DisplayAndContent.Language
		normPrimaryLang = variables.NormalizeLangForCache(primaryLang)
	}

	var profile lite_models.TelemetryProfileLite
	if boot.ProfileFound {
		if errDec := redis.UnmarshalMsgPackBytes(boot.ProfileRaw, &profile); errDec != nil {
			numan_log.Warn(ctx).Err(errDec).Dep(numan_log.DepRedis).Msg("telemetry_profile_read_failed")
		}
	} else if hasUserSettings {
		profile = cache_service.BuildTelemetryProfileFromSettings(userSettingsPayload, variables.TrustScoreInitial)
	}

	// ── SCAN MSGPACK ZERO-VECTOR + TRAITEMENT EN MÉMOIRE ────────────────────
	nUnique := len(uniquePostIDs)
	postsMeta := make([]redis.TelemetryPostMeta, nUnique)
	postsMetaOK := make([]bool, nUnique)
	var fallbackPosts map[int]post_models.PostPayload

	if boot.PostsErr == nil && len(boot.PostsRawByIdx) == nUnique {
		for idx, raw := range boot.PostsRawByIdx {
			if len(raw) == 0 {
				continue
			}
			if meta, ok := redis.ScanTelemetryPostMeta(raw); ok {
				if meta.ID == 0 {
					meta.ID = uniquePostIDs[idx]
				}
				postsMeta[idx] = meta
				postsMetaOK[idx] = true
			} else {
				var full post_models.PostPayload
				if errDec := redis.UnmarshalMsgPackBytes(raw, &full); errDec == nil {
					postsMeta[idx] = redis.TelemetryPostMeta{
						ID:               full.ID,
						UserID:           full.UserID,
						Visibility:       full.Visibility,
						PriorityLevel:    full.PriorityLevel,
						LikeCount:        full.LikeCount,
						CommentCount:     full.CommentCount,
						ViewCount:        full.ViewCount,
						ReportCount:      full.ReportCount,
						MediaCount:       len(full.MediaIDs),
						Lang:             full.Lang,
						CreatedAt:        full.CreatedAt,
						Hashtags:         full.Hashtags,
						IndirectHashtags: full.IndirectHashtags,
						Raw:              raw,
						ViewValStart:     -1,
					}
					postsMetaOK[idx] = true
					if fallbackPosts == nil {
						fallbackPosts = make(map[int]post_models.PostPayload, 4)
					}
					fallbackPosts[idx] = full
				}
			}
		}
	}

	postUpdated := make([]bool, nUnique)
	updatedIdxs := make([]int, 0, nUnique)
	telemetryEventsToEnqueue := make([]telemetry_models.TelemetryEvent, 0, len(job.Events))
	langWeightsChanged := false
	langWeightsCloned := false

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

	for i := range job.Events {
		ev := job.Events[i]
		isGhostScroll := ev.DwellTimeMs < variables.MaxGhostScrollTime && !ev.IsClicked && !ev.ProfileVisit && !ev.DeepScroll
		isCognitive := ev.DwellTimeMs >= variables.MinCognitiveReadTime || ev.IsClicked || ev.DeepScroll || ev.ProfileVisit

		if isGhostScroll {
			idx := postIdxByID[ev.PostID]
			if postsMetaOK[idx] && variables.IsSupportedLanguage(postsMeta[idx].Lang) && postsMeta[idx].Lang != primaryLang {
				cloneLangWeights()
				profile.LangWeights = applyLangWeightEventInPlace(profile.LangWeights, normPrimaryLang, postsMeta[idx].Lang, false, true)
				langWeightsChanged = true
			}
			continue
		}

		if isCognitive {
			idx := postIdxByID[ev.PostID]
			if postsMetaOK[idx] {
				postsMeta[idx].ViewCount++
				if !postUpdated[idx] {
					postUpdated[idx] = true
					updatedIdxs = append(updatedIdxs, idx)
				}
				if variables.IsSupportedLanguage(postsMeta[idx].Lang) {
					cloneLangWeights()
					profile.LangWeights = applyLangWeightEventInPlace(profile.LangWeights, normPrimaryLang, postsMeta[idx].Lang, true, false)
					langWeightsChanged = true
				}
			}
		}

		telemetryEventsToEnqueue = append(telemetryEventsToEnqueue, ev)
	}

	profileDirty := false
	userSettingsDirty := false
	if langWeightsChanged && len(profile.LangWeights) > 0 {
		profileDirty = true
		if hasUserSettings {
			userSettingsPayload.TelemetryLangWeights = profile.LangWeights
			userSettingsPayload.UpdatedAt = domain.NowMillis()
			if errVal := userSettingsPayload.Validate(); errVal == nil {
				userSettingsDirty = true
			}
		}
	}

	var userSettingsBytes []byte
	var releaseUserSettingsBuf func()
	if userSettingsDirty {
		var errEnc error
		userSettingsBytes, releaseUserSettingsBuf, errEnc = redis.MarshalMsgPackPooledBytes(userSettingsPayload)
		if errEnc != nil {
			numan_log.Warn(ctx).Err(errEnc).Dep(numan_log.DepRedis).Msg("telemetry_settings_cache_set_failed")
			userSettingsBytes = nil
		} else {
			defer releaseUserSettingsBuf()
		}
	}

	// ── RTT #2 : PATCH IN-PLACE POSTS + PRELOAD CORE (Auteurs + Fenêtres + Tags) ──
	var rankingOps []redis.TelemetryZAddItem
	var promoteTags []redis.TagLookupRequest
	settingsWrittenInPhase2 := false

	if len(updatedIdxs) > 0 {
		patchBuf := telemetryPostPatchBufPool.Get().(*bytes.Buffer)
		patchBuf.Reset()
		defer func() {
			if patchBuf.Cap() <= telemetryMaxPatchSlabCap {
				telemetryPostPatchBufPool.Put(patchBuf)
			}
		}()

		totalPatchBytes := 0
		for _, idx := range updatedIdxs {
			totalPatchBytes += len(postsMeta[idx].Raw) + 8
		}
		patchBuf.Grow(totalPatchBytes)

		offsets := make([]int, len(updatedIdxs))
		encodedItems := make([]redis.EncodedInt64Item, len(updatedIdxs))
		encodedIDs := make([]int64, len(updatedIdxs))

		publicMetas := make([]redis.TelemetryPostMeta, 0, len(updatedIdxs))
		authorSeen := make(map[int64]struct{}, min(len(updatedIdxs), 16))
		authorIDs := make([]int64, 0, min(len(updatedIdxs), 16))
		var tagSeen map[redis.TagLookupRequest]struct{}
		var tagLookups []redis.TagLookupRequest

		for i, idx := range updatedIdxs {
			meta := &postsMeta[idx]
			start := patchBuf.Len()
			patched, ok := redis.AppendPatchedPostViewMsgPack(patchBuf.AvailableBuffer(), meta, meta.ViewCount)
			if ok {
				_, _ = patchBuf.Write(patched)
			} else {
				var full post_models.PostPayload
				if fb, exists := fallbackPosts[idx]; exists {
					full = fb
				} else {
					_ = redis.UnmarshalMsgPackBytes(meta.Raw, &full)
				}
				full.ViewCount = meta.ViewCount
				rawFull, releaseFull, errFull := redis.MarshalMsgPackPooledBytes(full)
				if errFull == nil {
					_, _ = patchBuf.Write(rawFull)
					releaseFull()
				}
			}
			offsets[i] = start
			encodedIDs[i] = meta.ID

			if meta.Visibility != variables.PostVisibilityAll {
				var full post_models.PostPayload
				if fb, exists := fallbackPosts[idx]; exists {
					full = fb
				} else {
					_ = redis.UnmarshalMsgPackBytes(meta.Raw, &full)
				}
				full.ViewCount = meta.ViewCount
				cache_service.EvictPostFromPublicTrends(ctx, full)
				continue
			}

			publicMetas = append(publicMetas, *meta)
			if meta.UserID > 0 {
				if _, seen := authorSeen[meta.UserID]; !seen {
					authorSeen[meta.UserID] = struct{}{}
					authorIDs = append(authorIDs, meta.UserID)
				}
			}
			if len(meta.Hashtags) > 0 || len(meta.IndirectHashtags) > 0 {
				normLang := variables.NormalizeLangForCache(meta.Lang)
				if tagSeen == nil {
					tagSeen = make(map[redis.TagLookupRequest]struct{}, 32)
				}
				collectTags := func(list []string) {
					for _, rawTag := range list {
						clean, isAuto, okTag := service.NormalizeTagForBatch(ctx, rawTag)
						if !okTag || isAuto {
							continue
						}
						lk := redis.TagLookupRequest{Lang: normLang, CleanTag: clean}
						if _, dup := tagSeen[lk]; !dup {
							tagSeen[lk] = struct{}{}
							tagLookups = append(tagLookups, lk)
						}
					}
				}
				collectTags(meta.Hashtags)
				collectTags(meta.IndirectHashtags)
			}
		}

		allBytes := patchBuf.Bytes()
		for i := range updatedIdxs {
			end := len(allBytes)
			if i+1 < len(updatedIdxs) {
				end = offsets[i+1]
			}
			encodedItems[i] = redis.EncodedInt64Item{
				ID:   encodedIDs[i],
				Data: allBytes[offsets[i]:end],
			}
		}

		now := domain.NowTime()
		cutoffMs := domain.TimeToMillis(now.Add(-variables.AuthorPostWindowTTL))
		postIDStrs := make([]string, len(publicMetas))
		var winItems []redis.ZWindowTrackAndCountItem
		if len(publicMetas) > 0 {
			winItems = make([]redis.ZWindowTrackAndCountItem, len(publicMetas))
			for i := range publicMetas {
				p := &publicMetas[i]
				idStr := strconv.FormatInt(p.ID, 10)
				postIDStrs[i] = idStr
				winItems[i] = redis.ZWindowTrackAndCountItem{
					ID:        p.UserID,
					CutoffMs:  cutoffMs,
					CreatedMs: p.CreatedAt,
					Member:    idStr,
					TTL:       variables.AuthorPostWindowTTL,
				}
			}
		}

		phase2Req := redis.TelemetryPhase2Request{
			UpdatedPosts:      encodedItems,
			UpdatedPostIDs:    encodedIDs,
			SaveUserSettings:  userSettingsDirty && userSettingsBytes != nil,
			UserSettingsID:    callerID,
			UserSettingsBytes: userSettingsBytes,
			CallerID:          callerID,
			AuthorIDs:         authorIDs,
			WindowItems:       winItems,
			WindowCutoffMs:    cutoffMs,
			TagLookups:        tagLookups,
		}
		if phase2Req.SaveUserSettings {
			settingsWrittenInPhase2 = true
		}

		phase2Res := redis.ExecuteTelemetryPhase2(ctx, phase2Req)
		if phase2Res.PostsWriteErr != nil {
			numan_log.Warn(ctx).Err(phase2Res.PostsWriteErr).Dep(numan_log.DepRedis).Msg("telemetry_post_views_cache_update_failed")
		}
		if phase2Res.SettingsWriteErr != nil {
			numan_log.Warn(ctx).Err(phase2Res.SettingsWriteErr).Dep(numan_log.DepRedis).Msg("telemetry_settings_cache_set_failed")
		}

		if len(publicMetas) > 0 {
			var resolvedTags map[redis.TagLookupRequest]string
			if len(tagLookups) > 0 && len(phase2Res.TagResults) == len(tagLookups) {
				resolvedTags = make(map[redis.TagLookupRequest]string, len(tagLookups))
				for i, lk := range tagLookups {
					slug, needPromote := service.ResolveTagFromPreloaded(lk.CleanTag, phase2Res.TagResults[i])
					resolvedTags[lk] = slug
					if needPromote {
						promoteTags = append(promoteTags, lk)
					}
				}
			}
			rankingOps = cache_service.BuildTelemetryRankingOpsFromPreloaded(
				ctx, now, publicMetas, postIDStrs, phase2Res.AuthorsByID, phase2Res.WindowCounts, resolvedTags,
			)
		}
	}

	// ── RTT #3 : COMMIT WORKER (LangWeights + MOST Rankings + Write-Behind Telemetry) ──
	commitReq := redis.TelemetryCommitRequest{
		CallerID:              callerID,
		SaveProfile:           profileDirty,
		Profile:               profile,
		SaveUserSettings:      userSettingsDirty && !settingsWrittenInPhase2 && userSettingsBytes != nil,
		UserSettingsBytes:     userSettingsBytes,
		PromoteTags:           promoteTags,
		RankingOps:            rankingOps,
		EnqueueUserSettings:   userSettingsDirty,
		UserSettingsEnqueueID: userSettingsPayload.ID,
		UserSettingsPayload:   userSettingsPayload,
		TelemetryEvents:       telemetryEventsToEnqueue,
	}

	commitRes := redis.ExecuteTelemetryCommit(ctx, commitReq)
	if commitRes.ProfileErr != nil {
		numan_log.Warn(ctx).Err(commitRes.ProfileErr).Dep(numan_log.DepRedis).Msg("telemetry_lang_weights_cache_set_failed")
	}
	if commitRes.SettingsCacheErr != nil {
		numan_log.Warn(ctx).Err(commitRes.SettingsCacheErr).Dep(numan_log.DepRedis).Msg("telemetry_settings_cache_set_failed")
	}
	if commitRes.RankingErr != nil {
		numan_log.Warn(ctx).Err(commitRes.RankingErr).Dep(numan_log.DepRedis).Msg("batch_post_views_ranking_update_failed")
	}
	if commitRes.UserSettingsEnqueueErr != nil {
		numan_log.Error(ctx).Err(commitRes.UserSettingsEnqueueErr).Dep(numan_log.DepRedis).Action(numan_log.ActionUpdate).Msg("telemetry_lang_weights_enqueue_failed")
	}
	if commitRes.TelemetryEnqueueErr != nil {
		logEvt := numan_log.Error(ctx).Err(commitRes.TelemetryEnqueueErr).Dep(numan_log.DepRedis).Action(numan_log.ActionCreate)
		if len(telemetryEventsToEnqueue) == 1 {
			logEvt = logEvt.PostID(telemetryEventsToEnqueue[0].PostID)
		} else {
			logEvt = logEvt.Int("batch_size", len(telemetryEventsToEnqueue))
		}
		logEvt.Msg("telemetry_event_enqueue_failed")
		return commitRes.TelemetryEnqueueErr
	}

	return nil
}
