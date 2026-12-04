package moderation_service

import (
	"context"
	"encoding/json"
	"net/http"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/moderation_models"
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
			numan_log.Warn(ctx).Err(errPg).Int64("post_id", postID).Msg("Impossible de charger le post L3 lors du shadowban préventif")
			return
		}
		if len(postsPg) == 0 {
			return
		}
		postPayload = postsPg[0]
	}

	nowMs := domain.NowMillis()
	postPayload.Visibility = variables.PostVisibilityQuarantine
	postPayload.UpdatedAt = nowMs

	if errSet := object_cache_service.SetPostInObjectCache(ctx, postPayload); errSet != nil {
		numan_log.Warn(ctx).Err(errSet).Int64("post_id", postPayload.ID).Msg("Échec de mise en quarantaine L1 du post")
	}
	if errRem := cache_service.RemovePostFromUserProfile(ctx, postPayload.UserID, postPayload.ID); errRem != nil {
		numan_log.Warn(ctx).Err(errRem).Int64("post_id", postPayload.ID).Int64("user_id", postPayload.UserID).Msg("Échec du retrait L1 du post du profil auteur lors du shadowban préventif")
	}
	if errQ := redis.EnqueueDB(ctx, postPayload.ID, postPayload.UserID, redis.EntityPost, redis.ActionUpdate, postPayload, redis.TargetAll); errQ != nil {
		numan_log.Error(ctx).Err(errQ).Int64("post_id", postPayload.ID).Msg("Échec du Write-Behind de shadowban préventif du post")
	}

	// Mise en quarantaine préventive des médias rattachés
	for _, mediaID := range postPayload.MediaIDs {
		mediaPayload, errMed := postgres.FuncGetMedia(ctx, mediaID)
		if errMed != nil {
			numan_log.Warn(ctx).Err(errMed).Int64("post_id", postID).Int64("media_id", mediaID).Msg("Impossible de charger le média lors du shadowban préventif")
			continue
		}
		if mediaPayload.ID != 0 {
			mediaPayload.Visibility = variables.MediaVisibilityQuarantine
			mediaPayload.UpdatedAt = nowMs
			if errSet := object_cache_service.SetMediaInObjectCache(ctx, mediaPayload); errSet != nil {
				numan_log.Warn(ctx).Err(errSet).Int64("media_id", mediaPayload.ID).Msg("Échec de mise en quarantaine L1 du média")
			}
			if errQ := redis.EnqueueDB(ctx, mediaPayload.ID, mediaPayload.OwnerID, redis.EntityMedia, redis.ActionUpdate, mediaPayload, redis.TargetAll); errQ != nil {
				numan_log.Error(ctx).Err(errQ).Int64("media_id", mediaPayload.ID).Msg("Échec du Write-Behind de mise en quarantaine du média")
			}
		}
	}

	numan_log.Info(ctx).
		Entity("post", postID).
		Action(numan_log.ActionUpdate).
		Msg("Shadowban préventif appliqué au post et à ses médias suite au calcul d'impact de signalement.")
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
			numan_log.Warn(ctx).Err(errSet).Int64("media_id", mediaPayload.ID).Msg("Échec de mise en cache L1 du média approuvé")
		}
	} else {
		if errDel := object_cache_service.DeleteMediaFromObjectCache(ctx, mediaPayload.ID); errDel != nil {
			numan_log.Warn(ctx).Err(errDel).Int64("media_id", mediaPayload.ID).Msg("Échec d'invalidation L1 du média rejeté")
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
			numan_log.Warn(ctx).Err(errPg).Int64("post_id", input.PostID).Msg("Impossible de charger le post associé lors de la revue de quarantaine")
		} else if len(postsPg) > 0 {
			post := postsPg[0]
			if input.Decision == "approve" {
				post.Visibility = variables.PostVisibilityAll
				post.UpdatedAt = nowMs
				if errSet := object_cache_service.SetPostInObjectCache(ctx, post); errSet != nil {
					numan_log.Warn(ctx).Err(errSet).Int64("post_id", post.ID).Msg("Échec de mise à jour L1 du post approuvé")
				}
				if errAdd := cache_service.AddPostToUserProfile(ctx, post.UserID, post.ID, float64(post.CreatedAt)); errAdd != nil {
					numan_log.Warn(ctx).Err(errAdd).Int64("post_id", post.ID).Int64("user_id", post.UserID).Msg("Échec de ré-ajout L1 du post approuvé au profil")
				}
				if errQ := redis.EnqueueDB(ctx, post.ID, post.UserID, redis.EntityPost, redis.ActionUpdate, post, redis.TargetAll); errQ != nil {
					numan_log.Error(ctx).Err(errQ).Int64("post_id", post.ID).Msg("Échec du Write-Behind lors de l'approbation du post")
				}
			} else {
				post.Visibility = variables.PostVisibilityModerated
				post.UpdatedAt = nowMs
				if errDel := object_cache_service.DeletePostFromObjectCache(ctx, post.ID); errDel != nil {
					numan_log.Warn(ctx).Err(errDel).Int64("post_id", post.ID).Msg("Échec d'invalidation L1 du post modéré")
				}
				if errRem := cache_service.RemovePostFromUserProfile(ctx, post.UserID, post.ID); errRem != nil {
					numan_log.Warn(ctx).Err(errRem).Int64("post_id", post.ID).Int64("user_id", post.UserID).Msg("Échec de retrait L1 du post modéré du profil")
				}
				if errQ := redis.EnqueueDB(ctx, post.ID, post.UserID, redis.EntityPost, redis.ActionDelete, post, redis.TargetAll); errQ != nil {
					numan_log.Error(ctx).Err(errQ).Int64("post_id", post.ID).Msg("Échec du Write-Behind lors de la suppression du post modéré")
				}
			}
		}
	}

	// Publication asynchrone de l'événement de Trust Score (+0.05, -0.30 ou mise à 0.00)
	if errEvt := PublishTrustScoreEvent(ctx, mediaPayload.OwnerID, trustEvent, input.PostID, pkg.CleanStr(input.Reason)); errEvt != nil {
		numan_log.Error(ctx).Err(errEvt).Int64("owner_id", mediaPayload.OwnerID).Msg("Échec d'émission de l'événement TrustScore après revue de quarantaine")
		// Error already wrapped by PublishTrustScoreEvent; propagate it without wrapping again.
		return moderation_models.ReviewQuarantineOutput{}, errEvt
	}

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

	items := make([]moderation_models.QuarantinedMediaItem, 0, len(quarantinedMedia))
	for _, m := range quarantinedMedia {
		ownerScore := variables.TrustScoreInitial
		if ownerLite, errOwner := cache_service.GetUserLite(ctx, m.OwnerID); errOwner == nil && ownerLite.TrustScore > 0 {
			ownerScore = ownerLite.TrustScore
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
				numan_log.Warn(ctx).Err(errModStats).Int64("caller_id", callerID).Msg("Impossible de lire les statistiques de gouvernance pour l'administrateur")
			}
			if !isAdmin && (modStats == nil || modStats.ModeratorTrustScore <= variables.SuperModeratorTrustThreshold) {
				return moderation_models.GetModerationQueueOutput{}, numan_error.NewForbidden(numan_error.CodeForbidden, "File réservée aux Super-Modérateurs (fiabilité > 0.90).", nil)
			}
		}

		records, errRecs := cache_service.ListModerationQueueRecords(ctx, input.QueueType, offset, limit)
		if errRecs != nil {
			numan_log.Warn(ctx).Err(errRecs).Str("queue_type", input.QueueType).Msg("Échec du chargement de la sous-file ZSET de modération")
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
