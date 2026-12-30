package comment_service

import (
	"context"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/comment_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/compliance_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/compliance_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/notification_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/realtime_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// ############################################################################
// # SERVICE : CRÉATION DE COMMENTAIRE
// ############################################################################

// CreateComment gère la création d'un commentaire, l'attribution de son score
// initial selon l'autorité de l'auteur, et la mise à jour asynchrone des métriques.
func CreateComment(ctx context.Context, callerID int64, input comment_models.CreateCommentInput) error {

	// ── ÉTAPE 0 : VALIDATION DU PAYLOAD D'ENTRÉE ────────────────────────────
	if err := input.Validate(); err != nil {
		// Error already wrapped by comment_models.CreateCommentInput.Validate; propagate it without wrapping again.
		return err
	}

	// ── ÉTAPE 1 : NETTOYAGE ET VALIDATION DU CONTENU ────────────────────────

	cleanContent := pkg.CleanStr(input.Content)
	if cleanContent == "" {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Le commentaire ne peut pas être vide.", nil)
	}

	// ── ÉTAPE 2 : ÉVALUATION DE L'AUTORITÉ (SPEED CACHE L1) ─────────────────

	priorityLevel := 0
	var callerLitePtr *lite_models.UserLiteRequest

	if userLite, errCache := cache_service.GetUserLite(ctx, callerID); errCache == nil {
		callerLitePtr = &userLite
		if userLite.Grade >= 0 && userLite.Grade <= 4 {
			priorityLevel = userLite.Grade
		}
	}

	// ── ÉTAPE 3 : PRÉPARATION DU MODÈLE DE DONNÉES ──────────────────────────

	currentTime := domain.NowTime().Format(time.RFC3339)
	initialScore := priorityLevel * variables.CommentPriorityMultiplier // Remplace le '10000' magique

	commentPayload := comment_models.CommentPayload{
		ID:          pkg.SafeGenerateID(),
		PostID:      input.PostID,
		UserID:      callerID,
		Content:     cleanContent,
		Visibility:  0,
		LikeCount:   0,
		Score:       initialScore,
		ViaRepostID: input.ViaRepostID,
		CreatedAt:   currentTime,
		UpdatedAt:   currentTime,
	}

	if err := commentPayload.Validate(); err != nil {
		// Error already wrapped by comment_models.CommentPayload.Validate; propagate it without wrapping again.
		return err
	}

	// ── ÉTAPE 4 : CACHE HYBRIDE (ZSET + RAM L1) ET MISE À JOUR DU PARENT ────
	// On indexe systématiquement le commentaire en L1 (ZSET + Object Cache) même si le post parent
	// était évincé du cache L1 afin de ne jamais perdre la fraîcheur des commentaires nouvellement créés.
	if errZSet := object_cache_service.AddCommentToZSET(ctx, commentPayload.PostID, commentPayload.ID, float64(commentPayload.Score)); errZSet != nil {
		numan_log.Warn(ctx).Err(errZSet).Dep(numan_log.DepRedis).PostID(commentPayload.PostID).CommentID(commentPayload.ID).Msg("comment_zset_index_failed")
	}
	if errCache := object_cache_service.SetCommentInObjectCache(ctx, commentPayload); errCache != nil {
		numan_log.Warn(ctx).Err(errCache).Dep(numan_log.DepRedis).CommentID(commentPayload.ID).Msg("comment_cache_set_failed")
	}

	var postAuthorID int64
	if postPayload, errPost := object_cache_service.GetPostFromObjectCache(ctx, commentPayload.PostID); errPost == nil {
		// Mise à jour en Temps Réel du Post Parent
		postAuthorID = postPayload.UserID
		postPayload.CommentCount += 1

		if errPostCache := object_cache_service.SetPostInObjectCache(ctx, postPayload); errPostCache != nil {
			numan_log.Warn(ctx).Err(errPostCache).Dep(numan_log.DepRedis).PostID(postPayload.ID).Msg("comment_parent_post_counter_update_failed")
		}
		var postAuthorLite *lite_models.UserLiteRequest
		if postAuthorID == callerID {
			postAuthorLite = callerLitePtr
		}
		cache_service.UpdatePostRecommendationScoreWithAuthorLite(ctx, postPayload, postAuthorLite)
	}

	// ── ÉTAPE 5 : PERSISTANCE ASYNCHRONE (WRITE-BEHIND + LCEN EN 1 PIPELINE) ─

	batchItems := make([]redis.EnqueueItem, 0, 2)
	batchItems = append(batchItems, redis.EnqueueItem{
		ID:           commentPayload.ID,
		PartitionKey: 0,
		Entity:       redis.EntityComment,
		Action:       redis.ActionCreate,
		Data:         commentPayload,
		Target:       redis.TargetAll,
	})
	lcenItem, lcenLabel, hasLCEN := compliance_service.BuildLCENEnqueueItem(ctx, callerID, 0, compliance_models.LCENActionCreate, compliance_models.LCENEntityComment, commentPayload.ID)
	if hasLCEN {
		batchItems = append(batchItems, lcenItem)
	}

	errQueue := redis.EnqueueDBBatch(ctx, batchItems)
	if errQueue != nil {
		numan_log.Error(ctx).Err(errQueue).Dep(numan_log.DepRedis).CommentID(commentPayload.ID).Action(numan_log.ActionCreate).Msg("comment_create_enqueue_failed")
		// Error already wrapped by redis.EnqueueDBBatch; propagate it without wrapping again.
		return errQueue
	}
	if hasLCEN {
		compliance_service.RecordLCENMetric(lcenLabel)
	}

	// ── ÉTAPE 6 : SYNCHRONISATION LIVE MULTI-APPAREILS & NOTIFICATION ───────

	if errWS := realtime_service.DistributeToUser(ctx, variables.NotificationCommentCreated, commentPayload, callerID); errWS != nil {
		numan_log.Warn(ctx).Err(errWS).Dep(numan_log.DepWebSocket).CommentID(commentPayload.ID).Msg("comment_create_ws_distribute_failed")
	}

	if postAuthorID != 0 && postAuthorID != callerID {
		go func(authorID int64) {
			bgCtx := numan_log.DetachContext(ctx)
			errNotif := notification_service.DispatchNotification(bgCtx, authorID, callerID, variables.EventCommentAdded, commentPayload.ID)
			if errNotif != nil {
				numan_log.Warn(bgCtx).Err(errNotif).CommentID(commentPayload.ID).Msg("comment_notification_dispatch_failed")
			}
		}(postAuthorID)
	}

	return nil
}
