package moderation_service

import (
	"context"
	json "github.com/goccy/go-json"
	"net/http"
	"sync"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/media_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/moderation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/post_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/mongo"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// PublishTrustScoreEvent publie un événement de réputation dans la file Redis du Worker sans bloquer la requête HTTP.
func PublishTrustScoreEvent(ctx context.Context, userID int64, eventType string, targetID int64, reason string) error {
	if userID <= 0 {
		return nil
	}
	evt := moderation_models.TrustScoreEventPayload{
		EventID:      pkg.GenerateID(),
		UserID:       userID,
		EventType:    eventType,
		TargetID:     targetID,
		Reason:       reason,
		OccurredAtMs: domain.NowMillis(),
	}
	if errVal := evt.Validate(); errVal != nil {
		// Error already wrapped by moderation_models.TrustScoreEventPayload.Validate; propagate it without wrapping again.
		return errVal
	}
	payloadBytes, err := json.Marshal(evt)
	if err != nil {
		return numan_error.NewInternal(err)
	}
	if errQueue := redis.WorkerQueue.LPush(ctx, variables.WorkerQueueTrustScore, payloadBytes); errQueue != nil {
		return numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible de publier l'événement de réputation dans la file d'attente.",
			errQueue,
		)
	}
	return nil
}

// PublishTrustScoreBatchEvent publie un événement de réputation groupé pour plusieurs utilisateurs (max 500 par message).
func PublishTrustScoreBatchEvent(ctx context.Context, userIDs []int64, eventType string, targetID int64, reason string) error {
	if len(userIDs) == 0 {
		return nil
	}
	if len(userIDs) == 1 {
		return PublishTrustScoreEvent(ctx, userIDs[0], eventType, targetID, reason)
	}

	nowMs := domain.NowMillis()
	const maxBatch = 500
	for start := 0; start < len(userIDs); start += maxBatch {
		end := start + maxBatch
		if end > len(userIDs) {
			end = len(userIDs)
		}
		evt := moderation_models.TrustScoreEventPayload{
			EventID:      pkg.GenerateID(),
			UserIDs:      userIDs[start:end],
			EventType:    eventType,
			TargetID:     targetID,
			Reason:       reason,
			OccurredAtMs: nowMs,
		}
		if errVal := evt.Validate(); errVal != nil {
			return errVal
		}
		payloadBytes, err := json.Marshal(evt)
		if err != nil {
			return numan_error.NewInternal(err)
		}
		if errQueue := redis.WorkerQueue.LPush(ctx, variables.WorkerQueueTrustScore, payloadBytes); errQueue != nil {
			return numan_error.NewAppError(
				http.StatusInternalServerError,
				numan_error.CodeCacheError,
				"Impossible de publier l'événement de réputation groupé dans la file d'attente.",
				errQueue,
			)
		}
	}
	return nil
}

// ModBatchLikeService valide et empile un événement de réputation positif groupé pour un lot d'auteurs.
func ModBatchLikeService(ctx context.Context, callerID int64, input moderation_models.ModBatchLikeInput) (moderation_models.ModBatchLikeOutput, error) {
	if callerID <= 0 {
		return moderation_models.ModBatchLikeOutput{}, numan_error.NewUnauthorized(numan_error.CodeUnauthorized, "Authentification requise.", nil)
	}
	if errVal := input.Validate(); errVal != nil {
		// Error already wrapped by moderation_models.ModBatchLikeInput.Validate; propagate it without wrapping again.
		return moderation_models.ModBatchLikeOutput{}, errVal
	}

	nowMs := domain.NowMillis()
	eventID := pkg.GenerateID()
	evt := moderation_models.TrustScoreEventPayload{
		EventID:      eventID,
		UserIDs:      input.AuthorUserIDs,
		EventType:    variables.TrustTriggerModBatchLike,
		Reason:       pkg.CleanStr(input.Reason),
		OccurredAtMs: nowMs,
	}
	if errVal := evt.Validate(); errVal != nil {
		// Error already wrapped by moderation_models.TrustScoreEventPayload.Validate; propagate it without wrapping again.
		return moderation_models.ModBatchLikeOutput{}, errVal
	}

	payloadBytes, errMarshal := json.Marshal(evt)
	if errMarshal != nil {
		return moderation_models.ModBatchLikeOutput{}, numan_error.NewInternal(errMarshal)
	}
	if errQueue := redis.WorkerQueue.LPush(ctx, variables.WorkerQueueTrustScore, payloadBytes); errQueue != nil {
		return moderation_models.ModBatchLikeOutput{}, numan_error.NewAppError(
			http.StatusInternalServerError,
			numan_error.CodeCacheError,
			"Impossible d'enregistrer l'action groupée dans la file de réputation.",
			errQueue,
		)
	}

	return moderation_models.ModBatchLikeOutput{
		EventID:    eventID,
		UsersCount: len(input.AuthorUserIDs),
		QueuedAt:   nowMs,
	}, nil
}

// ApplyPreventiveShadowbanToPost masque préventivement un post (Visibility = 3) et ses médias (Visibility = 2) en L1, L2 et L3.
func ApplyPreventiveShadowbanToPost(ctx context.Context, postID int64) {
	postPayload, err := object_cache_service.GetPostFromObjectCache(ctx, postID)
	if err != nil || postPayload.ID == 0 {
		postsPg, errPg := postgres.FuncLoadPosts(ctx, []int64{postID}, 1, 0)
		if errPg != nil {
			numan_log.Warn(ctx).Err(errPg).Dep(numan_log.DepPostgres).PostID(postID).Msg("preventive_shadowban_post_load_failed")
			return
		}
		if len(postsPg) == 0 {
			return
		}
		postPayload = postsPg[0]
	}

	ApplyPreventiveShadowbanWithPost(ctx, postPayload)
}

// ApplyPreventiveShadowbanWithPost applique le shadowban préventif à partir d'un PostPayload déjà chargé en RAM,
// évitant une relecture redondante dans l'Object Cache Redis.
func ApplyPreventiveShadowbanWithPost(ctx context.Context, postPayload post_models.PostPayload) {
	if postPayload.ID == 0 {
		return
	}
	postID := postPayload.ID

	nowMs := domain.NowMillis()
	postPayload.Visibility = variables.PostVisibilityQuarantine
	postPayload.UpdatedAt = nowMs

	if errSet := object_cache_service.SetPostInObjectCache(ctx, postPayload); errSet != nil {
		numan_log.Warn(ctx).Err(errSet).Dep(numan_log.DepRedis).PostID(postPayload.ID).Msg("preventive_shadowban_post_cache_update_failed")
	}
	if errRem := cache_service.RemovePostFromUserProfile(ctx, postPayload.UserID, postPayload.ID); errRem != nil {
		numan_log.Warn(ctx).Err(errRem).Dep(numan_log.DepRedis).PostID(postPayload.ID).TargetUserID(postPayload.UserID).Msg("preventive_shadowban_profile_remove_failed")
	}
	if errQ := redis.EnqueueDB(ctx, postPayload.ID, postPayload.UserID, redis.EntityPost, redis.ActionUpdate, postPayload, redis.TargetAll); errQ != nil {
		numan_log.Error(ctx).Err(errQ).Dep(numan_log.DepRedis).Entity(string(redis.EntityPost), postPayload.ID).Action(numan_log.ActionUpdate).PostID(postPayload.ID).Msg("preventive_shadowban_post_enqueue_failed")
	}

	// Mise en quarantaine préventive des médias rattachés
	for _, mediaID := range postPayload.MediaIDs {
		mediaPayload, errMed := postgres.FuncGetMedia(ctx, mediaID)
		if errMed != nil {
			numan_log.Warn(ctx).Err(errMed).Dep(numan_log.DepPostgres).PostID(postID).MediaID(mediaID).Msg("preventive_shadowban_media_load_failed")
			continue
		}
		if mediaPayload.ID != 0 {
			mediaPayload.Visibility = variables.MediaVisibilityQuarantine
			mediaPayload.UpdatedAt = nowMs
			if errSet := object_cache_service.SetMediaInObjectCache(ctx, mediaPayload); errSet != nil {
				numan_log.Warn(ctx).Err(errSet).Dep(numan_log.DepRedis).MediaID(mediaPayload.ID).Msg("preventive_shadowban_media_cache_update_failed")
			}
			if errQ := redis.EnqueueDB(ctx, mediaPayload.ID, mediaPayload.OwnerID, redis.EntityMedia, redis.ActionUpdate, mediaPayload, redis.TargetAll); errQ != nil {
				numan_log.Error(ctx).Err(errQ).Dep(numan_log.DepRedis).Entity(string(redis.EntityMedia), mediaPayload.ID).Action(numan_log.ActionUpdate).MediaID(mediaPayload.ID).Msg("preventive_shadowban_media_enqueue_failed")
			}
		}
	}

	numan_log.Info(ctx).
		PostID(postID).
		Action(numan_log.ActionUpdate).
		Msg("preventive_shadowban_applied")
}

// ApplyPreventiveShadowbanBatch applique le shadowban préventif en lot sur des publications déjà chargées
// et/ou des IDs manquants en respectant la cascade stricte L1 -> L2 (Mongo) -> L3 (Postgres) en requêtes batchées,
// puis exécute en parallèle 1 seul pipeline Object Redis (Posts + UserTimeline + Media) et 1 seul EnqueueDBBatch.
func ApplyPreventiveShadowbanBatch(
	ctx context.Context,
	preloadedPosts []post_models.PostPayload,
	missingPostIDs []int64,
	skipL1Posts bool,
) error {
	if len(preloadedPosts) == 0 && len(missingPostIDs) == 0 {
		return nil
	}

	postsToShadow := make([]post_models.PostPayload, 0, len(preloadedPosts)+len(missingPostIDs))
	seenPostIDs := make(map[int64]struct{}, len(preloadedPosts)+len(missingPostIDs))
	for _, p := range preloadedPosts {
		if p.ID <= 0 {
			continue
		}
		if _, dup := seenPostIDs[p.ID]; dup {
			continue
		}
		seenPostIDs[p.ID] = struct{}{}
		postsToShadow = append(postsToShadow, p)
	}

	// 1. Chargement batch des posts manquants : L1 (si non déjà vérifié) -> L2 Mongo -> L3 Postgres
	if len(missingPostIDs) > 0 {
		pendingIDs := make([]int64, 0, len(missingPostIDs))
		for _, id := range missingPostIDs {
			if id <= 0 {
				continue
			}
			if _, dup := seenPostIDs[id]; dup {
				continue
			}
			seenPostIDs[id] = struct{}{}
			pendingIDs = append(pendingIDs, id)
		}

		// L1 Object Cache (optionnel si non déjà tenté par l'appelant)
		if !skipL1Posts && len(pendingIDs) > 0 {
			if l1Posts, l1Found, errL1 := object_cache_service.GetPostsSliceFromObjectCache(ctx, pendingIDs); errL1 == nil {
				remaining := pendingIDs[:0]
				for i, id := range pendingIDs {
					if l1Found[i] && l1Posts[i].ID != 0 {
						postsToShadow = append(postsToShadow, l1Posts[i])
					} else {
						remaining = append(remaining, id)
					}
				}
				pendingIDs = remaining
			}
		}

		// L2 MongoDB ($in en 1 requête)
		if len(pendingIDs) > 0 {
			if mongoPosts, errMongo := mongo.MongoLoadPosts(ctx, pendingIDs); errMongo == nil && len(mongoPosts) > 0 {
				foundInL2 := make(map[int64]struct{}, len(mongoPosts))
				for _, p := range mongoPosts {
					if p.ID != 0 {
						postsToShadow = append(postsToShadow, p)
						foundInL2[p.ID] = struct{}{}
					}
				}
				remaining := pendingIDs[:0]
				for _, id := range pendingIDs {
					if _, ok := foundInL2[id]; !ok {
						remaining = append(remaining, id)
					}
				}
				pendingIDs = remaining
			}
		}

		// L3 PostgreSQL (1 seule requête batch ANY($1) pour les reliquats L2)
		if len(pendingIDs) > 0 {
			postsPg, errPg := postgres.FuncLoadPosts(ctx, pendingIDs, len(pendingIDs), 0)
			if errPg != nil {
				numan_log.Warn(ctx).Err(errPg).Dep(numan_log.DepPostgres).Count(len(pendingIDs)).Msg("preventive_shadowban_post_load_failed")
			} else {
				for _, p := range postsPg {
					if p.ID != 0 {
						postsToShadow = append(postsToShadow, p)
					}
				}
			}
		}
	}

	if len(postsToShadow) == 0 {
		return nil
	}

	// 2. Collecte dédupliquée des MediaIDs attachés & chargement batch L1 -> L2 -> L3
	var uniqueMediaIDs []int64
	var seenMedia map[int64]struct{}
	for i := range postsToShadow {
		for _, mid := range postsToShadow[i].MediaIDs {
			if mid <= 0 {
				continue
			}
			if seenMedia == nil {
				seenMedia = make(map[int64]struct{}, len(postsToShadow))
			}
			if _, dup := seenMedia[mid]; !dup {
				seenMedia[mid] = struct{}{}
				uniqueMediaIDs = append(uniqueMediaIDs, mid)
			}
		}
	}

	var mediaToShadow []media_models.MediaPayload
	if len(uniqueMediaIDs) > 0 {
		mediaToShadow = make([]media_models.MediaPayload, 0, len(uniqueMediaIDs))
		pendingMedia := uniqueMediaIDs

		// L1 Media Object Cache (1 MGET)
		if l1Media := object_cache_service.GetMediaBatchFromObjectCache(ctx, pendingMedia); len(l1Media) > 0 {
			remaining := make([]int64, 0, len(pendingMedia)-len(l1Media))
			for _, mid := range pendingMedia {
				if m, ok := l1Media[mid]; ok && m.ID != 0 {
					mediaToShadow = append(mediaToShadow, m)
				} else {
					remaining = append(remaining, mid)
				}
			}
			pendingMedia = remaining
		}

		// L2 MongoDB (1 requête $in toutes visibilités)
		if len(pendingMedia) > 0 {
			if l2Media, errMongo := mongo.MongoLoadMediaByIDsAllVis(ctx, pendingMedia); errMongo == nil && len(l2Media) > 0 {
				remaining := make([]int64, 0, len(pendingMedia)-len(l2Media))
				for _, mid := range pendingMedia {
					if m, ok := l2Media[mid]; ok && m.ID != 0 {
						mediaToShadow = append(mediaToShadow, m)
					} else {
						remaining = append(remaining, mid)
					}
				}
				pendingMedia = remaining
			}
		}

		// L3 PostgreSQL (1 seule requête batch FuncLoadMediaBatch)
		if len(pendingMedia) > 0 {
			l3Media, errPg := postgres.FuncLoadMediaBatch(ctx, pendingMedia)
			if errPg != nil {
				numan_log.Warn(ctx).Err(errPg).Dep(numan_log.DepPostgres).Count(len(pendingMedia)).Msg("preventive_shadowban_media_load_failed")
			} else {
				for _, mid := range pendingMedia {
					if m, ok := l3Media[mid]; ok && m.ID != 0 {
						mediaToShadow = append(mediaToShadow, m)
					}
				}
			}
		}
	}

	// 3. Préparation des écritures L1 Object Redis + Write-Behind Core Redis en parallèle
	nowMs := domain.NowMillis()
	postWrites := make([]redis.ShadowbanPostWrite, len(postsToShadow))
	enqueueItems := make([]redis.EnqueueItem, 0, len(postsToShadow)+len(mediaToShadow))
	for i := range postsToShadow {
		postsToShadow[i].Visibility = variables.PostVisibilityQuarantine
		postsToShadow[i].UpdatedAt = nowMs
		p := postsToShadow[i]
		postWrites[i] = redis.ShadowbanPostWrite{
			PostID: p.ID,
			UserID: p.UserID,
			Post:   p,
		}
		enqueueItems = append(enqueueItems, redis.EnqueueItem{
			ID:           p.ID,
			PartitionKey: p.UserID,
			Entity:       redis.EntityPost,
			Action:       redis.ActionUpdate,
			Data:         p,
			Target:       redis.TargetAll,
		})
	}

	var mediaWrites []redis.ShadowbanMediaWrite
	if len(mediaToShadow) > 0 {
		mediaWrites = make([]redis.ShadowbanMediaWrite, len(mediaToShadow))
		for i := range mediaToShadow {
			mediaToShadow[i].Visibility = variables.MediaVisibilityQuarantine
			mediaToShadow[i].UpdatedAt = nowMs
			m := mediaToShadow[i]
			mediaWrites[i] = redis.ShadowbanMediaWrite{
				MediaID: m.ID,
				Media:   m,
			}
			enqueueItems = append(enqueueItems, redis.EnqueueItem{
				ID:           m.ID,
				PartitionKey: m.OwnerID,
				Entity:       redis.EntityMedia,
				Action:       redis.ActionUpdate,
				Data:         m,
				Target:       redis.TargetAll,
			})
		}
	}

	var (
		postSetErr  error
		timelineErr error
		mediaSetErr error
		enqueueErr  error
		wg          sync.WaitGroup
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		postSetErr, timelineErr, mediaSetErr = redis.ShadowbanObjectCachePipeline(ctx, postWrites, mediaWrites)
	}()
	go func() {
		defer wg.Done()
		enqueueErr = redis.EnqueueDBBatch(ctx, enqueueItems)
	}()
	wg.Wait()

	if postSetErr != nil {
		numan_log.Error(ctx).Err(postSetErr).Dep(numan_log.DepRedis).Count(len(postWrites)).Msg("preventive_shadowban_post_cache_update_failed")
		return numan_error.NewInternal(postSetErr)
	}
	if timelineErr != nil {
		numan_log.Warn(ctx).Err(timelineErr).Dep(numan_log.DepRedis).Count(len(postWrites)).Msg("preventive_shadowban_profile_remove_failed")
	}
	if mediaSetErr != nil {
		numan_log.Error(ctx).Err(mediaSetErr).Dep(numan_log.DepRedis).Count(len(mediaWrites)).Msg("preventive_shadowban_media_cache_update_failed")
		return numan_error.NewInternal(mediaSetErr)
	}
	if enqueueErr != nil {
		numan_log.Error(ctx).Err(enqueueErr).Dep(numan_log.DepRedis).Action(numan_log.ActionUpdate).Count(len(enqueueItems)).Msg("preventive_shadowban_post_enqueue_failed")
		return enqueueErr
	}

	evLog := numan_log.Info(ctx).
		Count(len(postsToShadow)).
		Action(numan_log.ActionUpdate)
	if len(postsToShadow) == 1 {
		evLog = evLog.PostID(postsToShadow[0].ID)
	}
	evLog.Msg("preventive_shadowban_applied")
	return nil
}

// ReviewQuarantineMedia traite la décision d'un modérateur sur un média/post en quarantaine.
func ReviewQuarantineMedia(ctx context.Context, moderatorID int64, input moderation_models.ReviewQuarantineInput) (moderation_models.ReviewQuarantineOutput, error) {
	if errVal := input.Validate(); errVal != nil {
		// Error already wrapped by moderation_models.ReviewQuarantineInput.Validate; propagate it without wrapping again.
		return moderation_models.ReviewQuarantineOutput{}, errVal
	}

	// Vérification de sécurité : le modérateur doit avoir Grade >= UserGradeModerator (3)
	modLite, errMod := cache_service.GetUserLite(ctx, moderatorID)
	if errMod != nil || modLite.Grade < variables.UserGradeModerator {
		var cause error
		if appErr, ok := numan_error.AsAppError(errMod); ok {
			cause = appErr.Err
		} else {
			cause = errMod
		}
		return moderation_models.ReviewQuarantineOutput{}, numan_error.NewForbidden(
			numan_error.CodeForbidden,
			"Accès réservé aux modérateurs et administrateurs.",
			cause,
		)
	}

	// Chargement du média (L2 -> L3)
	mediaPayload, errL2 := mongo.MongoGetMediaByID(ctx, input.MediaID)
	if errL2 != nil || mediaPayload.ID == 0 {
		var errPg error
		mediaPayload, errPg = postgres.FuncGetMedia(ctx, input.MediaID)
		if errPg != nil {
			// Error already wrapped by postgres.FuncGetMedia; propagate it without wrapping again.
			return moderation_models.ReviewQuarantineOutput{}, errPg
		}
		if mediaPayload.ID == 0 {
			return moderation_models.ReviewQuarantineOutput{}, numan_error.NewNotFound(
				numan_error.CodeNotFound,
				"Le média ciblé est introuvable.",
				nil,
			)
		}
	}

	nowMs := domain.NowMillis()
	var newMediaVisibility int
	var trustEvent string

	switch input.Decision {
	case "approve":
		newMediaVisibility = variables.MediaVisibilityPublic
		trustEvent = variables.TrustEventQuarantineApproved
	case "reject_minor":
		newMediaVisibility = variables.MediaVisibilityRejected
		trustEvent = variables.TrustEventMinorInfraction
	case "reject_major":
		newMediaVisibility = variables.MediaVisibilityRejected
		trustEvent = variables.TrustEventMajorInfraction
	default:
		return moderation_models.ReviewQuarantineOutput{}, numan_error.NewBadRequest(
			numan_error.CodeInvalidPayload,
			"Décision de modération invalide.",
			nil,
		)
	}

	mediaPayload.Visibility = newMediaVisibility
	mediaPayload.UpdatedAt = nowMs

	// Mise à jour L1 + Write-Behind L2/L3 du Média
	if newMediaVisibility == variables.MediaVisibilityPublic {
		if errSet := object_cache_service.SetMediaInObjectCache(ctx, mediaPayload); errSet != nil {
			numan_log.Warn(ctx).Err(errSet).Dep(numan_log.DepRedis).MediaID(mediaPayload.ID).Msg("quarantine_review_media_cache_update_failed")
		}
	} else {
		if errDel := object_cache_service.DeleteMediaFromObjectCache(ctx, mediaPayload.ID); errDel != nil {
			numan_log.Warn(ctx).Err(errDel).Dep(numan_log.DepRedis).MediaID(mediaPayload.ID).Msg("quarantine_review_media_cache_evict_failed")
		}
	}
	if errQueue := redis.EnqueueDB(ctx, mediaPayload.ID, mediaPayload.OwnerID, redis.EntityMedia, redis.ActionUpdate, mediaPayload, redis.TargetAll); errQueue != nil {
		// Error already wrapped by redis.EnqueueDB; propagate it without wrapping again.
		return moderation_models.ReviewQuarantineOutput{}, errQueue
	}

	// Si un PostID est associé, débloquer ou supprimer le post correspondant
	if input.PostID > 0 {
		postsPg, errPg := postgres.FuncLoadPosts(ctx, []int64{input.PostID}, 1, 0)
		if errPg != nil {
			numan_log.Warn(ctx).Err(errPg).Dep(numan_log.DepPostgres).PostID(input.PostID).Msg("quarantine_review_post_load_failed")
		} else if len(postsPg) > 0 {
			post := postsPg[0]
			if input.Decision == "approve" {
				post.Visibility = variables.PostVisibilityAll
				post.UpdatedAt = nowMs
				if errSet := object_cache_service.SetPostInObjectCache(ctx, post); errSet != nil {
					numan_log.Warn(ctx).Err(errSet).Dep(numan_log.DepRedis).PostID(post.ID).Msg("quarantine_review_post_cache_update_failed")
				}
				if errAdd := cache_service.AddPostToUserProfile(ctx, post.UserID, post.ID, float64(post.CreatedAt)); errAdd != nil {
					numan_log.Warn(ctx).Err(errAdd).Dep(numan_log.DepRedis).PostID(post.ID).TargetUserID(post.UserID).Msg("quarantine_review_post_profile_restore_failed")
				}
				if errQ := redis.EnqueueDB(ctx, post.ID, post.UserID, redis.EntityPost, redis.ActionUpdate, post, redis.TargetAll); errQ != nil {
					numan_log.Error(ctx).Err(errQ).Dep(numan_log.DepRedis).Entity(string(redis.EntityPost), post.ID).Action(numan_log.ActionUpdate).PostID(post.ID).Msg("quarantine_review_post_approve_enqueue_failed")
				}
			} else {
				post.Visibility = variables.PostVisibilityModerated
				post.UpdatedAt = nowMs
				if errDel := object_cache_service.DeletePostFromObjectCache(ctx, post.ID); errDel != nil {
					numan_log.Warn(ctx).Err(errDel).Dep(numan_log.DepRedis).PostID(post.ID).Msg("quarantine_review_post_cache_evict_failed")
				}
				if errRem := cache_service.RemovePostFromUserProfile(ctx, post.UserID, post.ID); errRem != nil {
					numan_log.Warn(ctx).Err(errRem).Dep(numan_log.DepRedis).PostID(post.ID).TargetUserID(post.UserID).Msg("quarantine_review_post_profile_remove_failed")
				}
				if errQ := redis.EnqueueDB(ctx, post.ID, post.UserID, redis.EntityPost, redis.ActionDelete, post, redis.TargetAll); errQ != nil {
					numan_log.Error(ctx).Err(errQ).Dep(numan_log.DepRedis).Entity(string(redis.EntityPost), post.ID).Action(numan_log.ActionDelete).PostID(post.ID).Msg("quarantine_review_post_delete_enqueue_failed")
				}
			}
		}
	}

	// Publication asynchrone de l'événement de Trust Score (+0.05, -0.30 ou mise à 0.00)
	if errEvt := PublishTrustScoreEvent(ctx, mediaPayload.OwnerID, trustEvent, input.PostID, pkg.CleanStr(input.Reason)); errEvt != nil {
		// Error already wrapped by PublishTrustScoreEvent; propagate it without wrapping again.
		return moderation_models.ReviewQuarantineOutput{}, errEvt
	}

	numan_log.Info(ctx).
		MediaID(mediaPayload.ID).
		TargetUserID(mediaPayload.OwnerID).
		Str("decision", input.Decision).
		Msg("quarantine_media_reviewed")

	return moderation_models.ReviewQuarantineOutput{
		MediaID:       mediaPayload.ID,
		NewVisibility: newMediaVisibility,
		TrustEvent:    trustEvent,
		UpdatedAt:     nowMs,
	}, nil
}

// GetModerationQueue récupère les médias en quarantaine et les signalements en attente (triés par priorité).
func GetModerationQueue(ctx context.Context, callerID int64, input moderation_models.GetModerationQueueInput) (moderation_models.GetModerationQueueOutput, error) {
	if errVal := input.Validate(); errVal != nil {
		// Error already wrapped by moderation_models.GetModerationQueueInput.Validate; propagate it without wrapping again.
		return moderation_models.GetModerationQueueOutput{}, errVal
	}

	modLite, errMod := cache_service.GetUserLite(ctx, callerID)
	if errMod != nil || modLite.Grade < variables.UserGradeModerator {
		var cause error
		if appErr, ok := numan_error.AsAppError(errMod); ok {
			cause = appErr.Err
		} else {
			cause = errMod
		}
		return moderation_models.GetModerationQueueOutput{}, numan_error.NewForbidden(
			numan_error.CodeForbidden,
			"Accès réservé aux modérateurs et administrateurs.",
			cause,
		)
	}

	limit := input.Limit
	if limit <= 0 || limit > 100 {
		limit = 50
	}
	offset := input.Offset
	if offset < 0 {
		offset = 0
	}

	quarantinedMedia, errMedia := postgres.FuncLoadQuarantinedMediaPaginated(ctx, limit, offset)
	if errMedia != nil {
		// Error already wrapped by postgres.FuncLoadQuarantinedMediaPaginated; propagate it without wrapping again.
		return moderation_models.GetModerationQueueOutput{}, errMedia
	}

	// Conversion explicite de *int en paramètre optionnel
	pendingReports, errReports := postgres.FuncLoadPendingReportsFilteredPaginated(
		ctx, limit, offset, input.OriginFilter, input.TargetTypeFilter,
	)
	if errReports != nil {
		// Error already wrapped by postgres.FuncLoadPendingReportsFilteredPaginated; propagate it without wrapping again.
		return moderation_models.GetModerationQueueOutput{}, errReports
	}

	uniqueOwnerIDs := make([]int64, 0, len(quarantinedMedia))
	ownerIdx := make(map[int64]int, len(quarantinedMedia))
	for _, m := range quarantinedMedia {
		if m.OwnerID > 0 {
			if _, exists := ownerIdx[m.OwnerID]; !exists {
				ownerIdx[m.OwnerID] = len(uniqueOwnerIDs)
				uniqueOwnerIDs = append(uniqueOwnerIDs, m.OwnerID)
			}
		}
	}
	ownerUsers, ownerFound := cache_service.GetUsersLiteSlice(ctx, uniqueOwnerIDs)

	items := make([]moderation_models.QuarantinedMediaItem, 0, len(quarantinedMedia))
	for _, m := range quarantinedMedia {
		ownerScore := variables.TrustScoreInitial
		if idx, exists := ownerIdx[m.OwnerID]; exists && ownerFound[idx] && ownerUsers[idx].TrustScore > 0 {
			ownerScore = ownerUsers[idx].TrustScore
		}
		itemPriority := ComputeGlobalModerationPriority(m.IAScore, ownerScore, 0.0, 0.0) // <-- Retrait de targetType
		items = append(items, moderation_models.QuarantinedMediaItem{
			MediaID:       m.ID,
			OwnerID:       m.OwnerID,
			OwnerScore:    ownerScore,
			IAScore:       m.IAScore,
			PriorityScore: itemPriority,
			SignedURL:     m.StoragePath,
			CreatedAt:     m.CreatedAt,
		})
	}

	stats := moderation_models.ModerationQueueStats{
		TotalQuarantinedMedia: len(items),
		TotalPendingReports:   len(pendingReports),
	}
	for _, rep := range pendingReports {
		switch rep.ReportOrigin {
		case variables.ReportOriginAutoAI:
			stats.AutoAIReportsCount++
		case variables.ReportOriginHybrid:
			stats.HybridReportsCount++
		case variables.ReportOriginSystem:
			stats.SystemReportsCount++
		default:
			stats.UserReportsCount++
		}
	}

	output := moderation_models.GetModerationQueueOutput{
		Stats:            stats,
		QuarantinedMedia: items,
		PendingReports:   pendingReports,
	}

	// Récupération dynamique depuis les ZSETs Redis si une sous-file spécifique est demandée (§C.9–C.12)
	if input.QueueType != "" {
		isAdmin := modLite.Grade >= variables.UserGradeAdmin
		if input.QueueType == variables.ModerationQueueAdmin && !isAdmin {
			return moderation_models.GetModerationQueueOutput{}, numan_error.NewForbidden(numan_error.CodeForbidden, "File réservée aux administrateurs.", nil)
		}
		if input.QueueType == variables.ModerationQueueFinalVote {
			modStats, errModStats := cache_service.GetOrInitModeratorStats(ctx, callerID, modLite.Grade)
			if errModStats != nil {
				if !isAdmin {
					// Error already wrapped by cache_service.GetOrInitModeratorStats; propagate it without wrapping again.
					return moderation_models.GetModerationQueueOutput{}, errModStats
				}
				numan_log.Warn(ctx).Err(errModStats).Dep(numan_log.DepRedis).Msg("moderator_stats_load_failed_for_admin")
			}
			if !isAdmin && (modStats == nil || modStats.ModeratorTrustScore <= variables.SuperModeratorTrustThreshold) {
				return moderation_models.GetModerationQueueOutput{}, numan_error.NewForbidden(numan_error.CodeForbidden, "File réservée aux Super-Modérateurs (fiabilité > 0.90).", nil)
			}
		}

		records, errRecs := cache_service.ListModerationQueueRecords(ctx, input.QueueType, offset, limit)
		if errRecs != nil {
			numan_log.Warn(ctx).Err(errRecs).Dep(numan_log.DepRedis).Str("queue_type", input.QueueType).Msg("moderation_queue_records_load_failed")
		} else {
			views := make([]moderation_models.ModerationTicketPublicView, 0, len(records))
			for _, r := range records {
				views = append(views, ToPublicTicketView(r, isAdmin))
			}
			output.QueueTickets = views
		}
	}

	return output, nil
}
