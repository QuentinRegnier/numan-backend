package repost_service

import (
	"context"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/post_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/repost_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/realtime_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// CreateRepost crée un alias léger de republication pointant systématiquement vers le post racine.
// Respecte la règle anti-chaîne, l'idempotence stricte (409 CodeAlreadyReposted), le compteur dénormalisé
// repost_count en L1 et la persistance asynchrone Write-Behind via redis.EnqueueDB (<5ms).
func CreateRepost(ctx context.Context, callerID int64, input repost_models.CreateRepostInput) (repost_models.CreateRepostOutput, error) {
	if err := input.Validate(); err != nil {
		return repost_models.CreateRepostOutput{}, err
	}
	return createRepostValidated(ctx, callerID, input)
}

// CreateRepostValidated exécute CreateRepost en supposant input déjà validé par l'appelant.
func CreateRepostValidated(ctx context.Context, callerID int64, input repost_models.CreateRepostInput) (repost_models.CreateRepostOutput, error) {
	return createRepostValidated(ctx, callerID, input)
}

func createRepostValidated(ctx context.Context, callerID int64, input repost_models.CreateRepostInput) (repost_models.CreateRepostOutput, error) {
	if callerID <= 0 {
		return repost_models.CreateRepostOutput{}, numan_error.NewBadRequest(
			numan_error.CodeInvalidPayload,
			"L'identifiant de l'utilisateur doit être strictement positif.",
			nil,
		)
	}

	// 1. Règle anti-chaîne : résolution vers le post original racine
	rootPostID := cache_service.ResolveRootPostIDCascade(ctx, input.PostID)

	// 2. Chargement du post original (fast-path L1 direct -> fallback cascade L1/L2/L3) et contrôle de visibilité / blocage
	var targetPost post_models.PostPayload
	if cached, errCache := object_cache_service.GetPostFromObjectCache(ctx, rootPostID); errCache == nil && cached.ID > 0 {
		targetPost = cached
	} else {
		posts, errLoad := object_cache_service.GetPostsView(ctx, []int64{rootPostID})
		if errLoad != nil {
			return repost_models.CreateRepostOutput{}, errLoad
		}
		if len(posts) == 0 || posts[0].ID <= 0 {
			return repost_models.CreateRepostOutput{}, numan_error.NewNotFound(
				numan_error.CodeNotFound,
				"Publication introuvable.",
				nil,
			)
		}
		targetPost = posts[0]
	}

	// Statut supprimé ou modéré -> 404 NotFound
	if targetPost.Visibility == variables.PostVisibilityDeleted || targetPost.Visibility == variables.PostVisibilityModerated {
		return repost_models.CreateRepostOutput{}, numan_error.NewNotFound(
			numan_error.CodeNotFound,
			"Publication introuvable.",
			nil,
		)
	}

	// Blocage bidirectionnel auteur <-> lecteur -> 404 NotFound (stealth, 1 seul RTT L1 pipeline)
	if targetPost.UserID != callerID {
		authorToCaller, callerToAuthor := cache_service.BilateralRelationValues(ctx, targetPost.UserID, callerID)
		if authorToCaller == variables.RelationStateBlocked || callerToAuthor == variables.RelationStateBlocked {
			return repost_models.CreateRepostOutput{}, numan_error.NewNotFound(
				numan_error.CodeNotFound,
				"Publication introuvable.",
				nil,
			)
		}
	}

	// Seules les publications publiques (visibility == 0) peuvent être republiées
	if targetPost.Visibility != variables.PostVisibilityAll {
		return repost_models.CreateRepostOutput{}, numan_error.NewForbidden(
			numan_error.CodeForbidden,
			"Cette publication est privée et ne peut pas être republiée.",
			nil,
		)
	}

	// 3. Idempotence stricte (user_id, original_post_id) en O(1) L1
	if !cache_service.TryAddRepostIdempotency(ctx, rootPostID, callerID) {
		return repost_models.CreateRepostOutput{}, numan_error.NewConflict(
			numan_error.CodeAlreadyReposted,
			"Vous avez déjà republié cette publication.",
			nil,
		)
	}

	// 4. Création de l'entité légère RepostPayload
	repostID := pkg.SafeGenerateID()
	nowMs := domain.NowMillis()
	payload := repost_models.RepostPayload{
		ID:             repostID,
		UserID:         callerID,
		OriginalPostID: rootPostID,
		CreatedAt:      nowMs,
	}
	if errVal := payload.Validate(); errVal != nil {
		cache_service.TryRemoveRepostIdempotency(ctx, rootPostID, callerID)
		return repost_models.CreateRepostOutput{}, errVal
	}

	// 5. Mises à jour synchrones L1 (<5ms) : Object Cache, user_reposts_index, repost_count
	if errObj := cache_service.SetRepostInObjectCacheValidated(ctx, payload); errObj != nil {
		numan_log.Warn(ctx).Err(errObj).Dep(numan_log.DepRedis).PostID(rootPostID).Int64("repost_id", repostID).Msg("repost_l1_object_set_failed")
	}
	if errIdx := cache_service.AddRepostToUserIndex(ctx, callerID, repostID, rootPostID, nowMs); errIdx != nil {
		numan_log.Warn(ctx).Err(errIdx).Dep(numan_log.DepRedis).PostID(rootPostID).Int64("repost_id", repostID).Msg("repost_l1_user_index_add_failed")
	}

	updatedPost := incrementPostRepostCountL1(ctx, targetPost, +1)

	// 6. Write-Behind asynchrone vers L2 MongoDB, L3 PostgreSQL et Fan-Out / VIP Tag Worker
	if errQ := redis.EnqueueDB(ctx, repostID, rootPostID, redis.EntityRepost, redis.ActionCreate, payload, redis.TargetAll); errQ != nil {
		// Rollback L1 pour maintenir la cohérence
		cache_service.TryRemoveRepostIdempotency(ctx, rootPostID, callerID)
		_ = cache_service.DeleteRepostFromObjectCache(ctx, repostID)
		_ = cache_service.RemoveRepostFromUserIndex(ctx, callerID, repostID, rootPostID)
		_ = incrementPostRepostCountL1(ctx, updatedPost, -1)
		numan_log.Error(ctx).Err(errQ).Dep(numan_log.DepRedis).PostID(rootPostID).Int64("repost_id", repostID).Int64("actor_id", callerID).Msg("repost_create_enqueue_failed")
		return repost_models.CreateRepostOutput{}, errQ
	}

	if errWS := realtime_service.DistributeToUser(ctx, variables.NotificationRepostCreated, payload, callerID); errWS != nil {
		numan_log.Warn(ctx).Err(errWS).Dep(numan_log.DepWebSocket).PostID(rootPostID).Int64("repost_id", repostID).Msg("repost_create_ws_distribute_failed")
	}

	numan_log.Info(ctx).
		Action(numan_log.ActionCreate).
		PostID(rootPostID).
		Int64("repost_id", repostID).
		Int64("actor_id", callerID).
		Bool("resolved_from_repost", rootPostID != input.PostID).
		Msg("repost_created")

	return repost_models.CreateRepostOutput{
		RepostID:       repostID,
		OriginalPostID: rootPostID,
		CreatedAt:      nowMs,
	}, nil
}

// incrementPostRepostCountL1 met à jour le compteur dénormalisé repost_count en L1 avec garde-fou >= 0
// à partir du snapshot post déjà chargé (sans double lecture Redis).
func incrementPostRepostCountL1(ctx context.Context, post post_models.PostPayload, delta int) post_models.PostPayload {
	post.RepostCount += delta
	if post.RepostCount < 0 {
		post.RepostCount = 0
	}
	if errSet := object_cache_service.SetPostInObjectCache(ctx, post); errSet != nil {
		numan_log.Warn(ctx).Err(errSet).Dep(numan_log.DepRedis).PostID(post.ID).Msg("repost_count_l1_update_failed")
	}
	return post
}
