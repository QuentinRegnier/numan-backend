package comment_service

import (
	"context"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/comment_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/compliance_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/compliance_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/realtime_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/security_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// ############################################################################
// # SERVICE : SUPPRESSION DE COMMENTAIRE (SOFT DELETE)
// ############################################################################

// DeleteComment gère la rétractation d'un commentaire (Purge L1, Soft Delete asynchrone et décrémentation du parent).
func DeleteComment(ctx context.Context, callerID int64, input comment_models.DeleteCommentInput) error {
	if err := input.Validate(); err != nil {
		// Error already wrapped by comment_models.DeleteCommentInput.Validate; propagate it without wrapping again.
		return err
	}

	// ── ÉTAPE 1 : VÉRIFICATION DES DROITS (SÉCURITÉ) ────────────────────────

	// LeftComment gère déjà ses propres numan_error (NotFound ou Forbidden), on retourne directement
	commentPayload, errSecurity := security_service.LeftComment(ctx, input.CommentID, callerID)
	if errSecurity != nil {
		// Error already wrapped by security_service.LeftComment; propagate it without wrapping again.
		return errSecurity
	}

	// ── ÉTAPE 2 : PURGE DU CACHE L1 ET PRÉPARATION DU SOFT DELETE ───────────

	if errDel := object_cache_service.DeleteCommentFromObjectCache(ctx, commentPayload.ID); errDel != nil {
		numan_log.Warn(ctx).Err(errDel).Dep(numan_log.DepRedis).CommentID(commentPayload.ID).Msg("comment_cache_delete_failed")
	}
	if errRem := object_cache_service.RemoveCommentFromZSET(ctx, commentPayload.PostID, commentPayload.ID); errRem != nil {
		numan_log.Warn(ctx).Err(errRem).Dep(numan_log.DepRedis).PostID(commentPayload.PostID).CommentID(commentPayload.ID).Msg("comment_zset_remove_failed")
	}

	// Décrémentation en Temps Réel du Post Parent
	if postPayload, errPost := object_cache_service.GetPostFromObjectCache(ctx, commentPayload.PostID); errPost == nil {
		postPayload.CommentCount -= 1
		if postPayload.CommentCount < 0 {
			postPayload.CommentCount = 0
		}

		if errPostCache := object_cache_service.SetPostInObjectCache(ctx, postPayload); errPostCache != nil {
			numan_log.Warn(ctx).Err(errPostCache).Dep(numan_log.DepRedis).PostID(postPayload.ID).Msg("comment_delete_parent_post_counter_update_failed")
		}
		cache_service.UpdatePostRecommendationScore(ctx, postPayload)
	}

	// Application du statut de suppression logicielle
	commentPayload.Visibility = -1

	// ── ÉTAPE 3 : DÉLÉGATION AUX WORKERS BATCH (WRITE-BEHIND) ───────────────

	// L'ActionDelete va ordonner aux workers (most_cache, mongo, postgres)
	// de répercuter le -1 sur le CommentCount du post parent en BDD.
	batchItems := make([]redis.EnqueueItem, 0, 2)
	batchItems = append(batchItems, redis.EnqueueItem{
		ID:           commentPayload.ID,
		PartitionKey: commentPayload.PostID,
		Entity:       redis.EntityComment,
		Action:       redis.ActionDelete,
		Data:         commentPayload,
		Target:       redis.TargetAll,
	})
	lcenItem, lcenLabel, hasLCEN := compliance_service.BuildLCENEnqueueItem(ctx, callerID, 0, compliance_models.LCENActionDelete, compliance_models.LCENEntityComment, commentPayload.ID)
	if hasLCEN {
		batchItems = append(batchItems, lcenItem)
	}

	errQueue := redis.EnqueueDBBatch(ctx, batchItems)
	if errQueue != nil {
		numan_log.Error(ctx).Err(errQueue).Dep(numan_log.DepRedis).CommentID(commentPayload.ID).Action(numan_log.ActionDelete).Msg("comment_delete_enqueue_failed")
		// Error already wrapped by redis.EnqueueDBBatch; propagate it without wrapping again.
		return errQueue
	}
	if hasLCEN {
		compliance_service.RecordLCENMetric(lcenLabel)
	}

	wsPayload := map[string]any{
		"comment_id": commentPayload.ID,
		"post_id":    commentPayload.PostID,
		"user_id":    commentPayload.UserID,
	}
	if errWS := realtime_service.DistributeToUser(ctx, variables.NotificationCommentDeleted, wsPayload, callerID); errWS != nil {
		numan_log.Warn(ctx).Err(errWS).Dep(numan_log.DepWebSocket).CommentID(commentPayload.ID).Msg("comment_delete_ws_distribute_failed")
	}

	return nil
}
