package repost_service

import (
	"context"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/post_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/repost_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/realtime_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// DeleteRepost annule/supprime une republication de l'utilisateur courant de manière idempotente.
// Empêche tout compteur repost_count négatif (>= 0) et déclenche le Write-Behind (soft-delete L3, delete L2, retrait tag VIP).
func DeleteRepost(ctx context.Context, callerID int64, input repost_models.DeleteRepostInput) error {
	if err := input.Validate(); err != nil {
		return err
	}
	return deleteRepostValidated(ctx, callerID, input)
}

// DeleteRepostValidated exécute DeleteRepost en supposant input déjà validé par l'appelant.
func DeleteRepostValidated(ctx context.Context, callerID int64, input repost_models.DeleteRepostInput) error {
	return deleteRepostValidated(ctx, callerID, input)
}

func deleteRepostValidated(ctx context.Context, callerID int64, input repost_models.DeleteRepostInput) error {
	if callerID <= 0 {
		return numan_error.NewBadRequest(
			numan_error.CodeInvalidPayload,
			"L'identifiant de l'utilisateur doit être strictement positif.",
			nil,
		)
	}

	// 1. Résolution racine (accepte aussi bien original_post_id que repost_id)
	rootPostID := cache_service.ResolveRootPostIDCascade(ctx, input.PostID)
	var knownRepostID int64
	if rootPostID != input.PostID {
		knownRepostID = input.PostID
	}

	// 2. Idempotence : si l'utilisateur n'a pas republié ce post, retour idempotent sans décrément négatif
	if !cache_service.TryRemoveRepostIdempotency(ctx, rootPostID, callerID) {
		return nil
	}

	// 3. Nettoyage synchrone L1 (<5ms)
	if knownRepostID > 0 {
		_ = cache_service.DeleteRepostFromObjectCache(ctx, knownRepostID)
	}
	if errIdx := cache_service.RemoveRepostFromUserIndex(ctx, callerID, knownRepostID, rootPostID); errIdx != nil {
		numan_log.Warn(ctx).Err(errIdx).Dep(numan_log.DepRedis).PostID(rootPostID).Int64("actor_id", callerID).Msg("repost_l1_user_index_remove_failed")
	}

	// Décrément protégé (>= 0) du compteur repost_count en L1
	if cachedPost, errPost := object_cache_service.GetPostFromObjectCache(ctx, rootPostID); errPost == nil && cachedPost.ID > 0 {
		_ = incrementPostRepostCountL1(ctx, cachedPost, -1)
		_ = cache_service.RemoveVIPRepostTag(ctx, cachedPost, callerID)
	} else {
		_ = cache_service.RemoveVIPRepostTag(ctx, post_models.PostPayload{ID: rootPostID}, callerID)
	}

	// 4. Write-Behind asynchrone (soft-delete L3, delete L2, retrait tag VIP si nécessaire)
	nowMs := domain.NowMillis()
	delPayload := repost_models.RepostPayload{
		ID:             knownRepostID,
		UserID:         callerID,
		OriginalPostID: rootPostID,
		DeletedAt:      &nowMs,
	}
	if errQ := redis.EnqueueDB(ctx, knownRepostID, rootPostID, redis.EntityRepost, redis.ActionDelete, delPayload, redis.TargetAll); errQ != nil {
		numan_log.Error(ctx).Err(errQ).Dep(numan_log.DepRedis).PostID(rootPostID).Int64("actor_id", callerID).Msg("repost_delete_enqueue_failed")
		return errQ
	}

	if errWS := realtime_service.DistributeToUser(ctx, variables.NotificationRepostDeleted, delPayload, callerID); errWS != nil {
		numan_log.Warn(ctx).Err(errWS).Dep(numan_log.DepWebSocket).PostID(rootPostID).Int64("repost_id", knownRepostID).Msg("repost_delete_ws_distribute_failed")
	}

	numan_log.Info(ctx).
		Action(numan_log.ActionDelete).
		PostID(rootPostID).
		Int64("repost_id", knownRepostID).
		Int64("actor_id", callerID).
		Msg("repost_deleted")

	return nil
}
