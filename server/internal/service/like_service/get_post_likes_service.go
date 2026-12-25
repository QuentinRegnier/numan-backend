package like_service

import (
	"context"
	"sync"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/auth_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/like_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/media_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/post_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/mongo"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/media_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// ############################################################################
// # SERVICE : RÉCUPÉRATION DES ABONNÉS AYANT LIKÉ UN POST
// ############################################################################

// GetPostLikes récupère les abonnés ayant liké un post en appliquant les règles de visibilité.
func GetPostLikes(ctx context.Context, input like_models.GetPostLikesInput) (like_models.GetPostLikesOutput, error) {
	if err := input.Validate(); err != nil {
		// Error already wrapped by like_models.GetPostLikesInput.Validate; propagate it without wrapping again.
		return like_models.GetPostLikesOutput{}, err
	}
	if input.Limit == 0 {
		input.Limit = 20
	}

	// ── ÉTAPE 1 : CONTRÔLE D'ACCÈS AU POST (CASCADE L1 -> L2 -> L3) ─────────

	var postPayload post_models.PostPayload
	var isPostFound bool

	if cachedPost, errCache := object_cache_service.GetPostFromObjectCache(ctx, input.PostID); errCache == nil {
		postPayload = cachedPost
		isPostFound = true
	} else {
		// TENTATIVE L2 (MongoDB - Warm Storage)
		postsFromMongo, errMongo := mongo.MongoLoadPosts(ctx, []int64{input.PostID})
		if errMongo == nil && len(postsFromMongo) > 0 {
			postPayload = postsFromMongo[0]
			isPostFound = true

			go func(p post_models.PostPayload) {
				bgCtx := numan_log.DetachContext(ctx)
				if errSet := object_cache_service.SetPostInObjectCache(bgCtx, p); errSet != nil {
					numan_log.Warn(bgCtx).Err(errSet).Dep(numan_log.DepRedis).PostID(p.ID).Action(numan_log.ActionHydrate).Msg("post_likes_post_l1_rehydrate_from_l2_failed")
				}
			}(postPayload)

		} else {
			// TENTATIVE L3 (PostgreSQL - Cold Storage)
			postsFromPostgres, errPg := postgres.FuncLoadPosts(ctx, []int64{input.PostID}, 1, 0)
			if errPg != nil {
				// Error already wrapped by postgres.FuncLoadPosts; propagate it without wrapping again.
				return like_models.GetPostLikesOutput{}, errPg
			}

			if len(postsFromPostgres) > 0 {
				postPayload = postsFromPostgres[0]
				isPostFound = true

				if errSet := object_cache_service.SetPostInObjectCache(ctx, postPayload); errSet != nil {
					numan_log.Warn(ctx).Err(errSet).Dep(numan_log.DepRedis).PostID(postPayload.ID).Action(numan_log.ActionHydrate).Msg("post_likes_post_l1_rehydrate_from_l3_failed")
				}

				go func(p post_models.PostPayload) {
					bgCtx := numan_log.DetachContext(ctx)
					if errQueue := redis.EnqueueDB(bgCtx, p.ID, p.UserID, redis.EntityPost, redis.ActionUpdate, p, redis.TargetMongo); errQueue != nil {
						numan_log.Warn(bgCtx).Err(errQueue).Dep(numan_log.DepRedis).PostID(p.ID).Action(numan_log.ActionHydrate).Msg("post_likes_post_l2_rehydrate_enqueue_failed")
					}
				}(postPayload)
			}
		}
	}

	if !isPostFound || postPayload.Visibility == variables.PostVisibilityDeleted {
		return like_models.GetPostLikesOutput{}, numan_error.NewNotFound(numan_error.CodeNotFound, "Publication introuvable ou supprimée.", nil)
	}

	// Matrice de Confidentialité
	if postPayload.UserID != input.CallerID {
		relationState := cache_service.RelationValue(ctx, postPayload.UserID, input.CallerID)

		if relationState == variables.RelationStateBlocked {
			return like_models.GetPostLikesOutput{}, numan_error.NewForbidden(numan_error.CodeForbidden, "Accès refusé.", nil)
		}
		if postPayload.Visibility == variables.PostVisibilitySubcriber && relationState < variables.RelationStateFollow { // Réservé aux Abonnés
			return like_models.GetPostLikesOutput{}, numan_error.NewForbidden(numan_error.CodeForbidden, "Liste des likes réservée aux abonnés de l'auteur.", nil)
		}
		if postPayload.Visibility == variables.PostVisibilityFriend && relationState != variables.RelationStateFriend { // Réservé aux Amis
			return like_models.GetPostLikesOutput{}, numan_error.NewForbidden(numan_error.CodeForbidden, "Liste des likes réservée aux amis de l'auteur.", nil)
		}
		if postPayload.Visibility < variables.PostVisibilityAll || postPayload.Visibility > variables.PostVisibilityFriend {
			return like_models.GetPostLikesOutput{}, numan_error.NewForbidden(numan_error.CodeForbidden, "Accès refusé.", nil)
		}
	}

	// ── ÉTAPE 2 : RÉCUPÉRATION DES LIKES (L2 Mongo -> L3 Postgres) ──────────

	var userIDsThatLiked []int64

	// On tente Mongo (L2) d'abord
	userIDsThatLiked, errMongo := mongo.MongoGetPostLikes(ctx, input.PostID, input.Limit, input.Offset)

	// Si Mongo échoue ou ne renvoie rien (Cache miss), on tape Postgres (L3)
	if errMongo != nil || len(userIDsThatLiked) == 0 {
		likesFromPostgres, errPg := postgres.FuncLoadLikes(ctx, 0, input.PostID, 0, input.Limit, 0)
		if errPg != nil {
			// Error already wrapped by postgres.FuncLoadLikes; propagate it without wrapping again.
			return like_models.GetPostLikesOutput{}, errPg
		}

		if len(likesFromPostgres) > 0 {
			userIDsThatLiked = make([]int64, 0, len(likesFromPostgres))
			l2Items := make([]redis.EnqueueItem, 0, len(likesFromPostgres))
			for _, likePayload := range likesFromPostgres {
				userIDsThatLiked = append(userIDsThatLiked, likePayload.UserID)
				l2Items = append(l2Items, redis.EnqueueItem{
					ID:           likePayload.ID,
					PartitionKey: likePayload.TargetID,
					Entity:       redis.EntityLike,
					Action:       redis.ActionUpdate,
					Data:         likePayload,
					Target:       redis.TargetMongo,
				})
			}
			go func(items []redis.EnqueueItem) {
				bgCtx := numan_log.DetachContext(ctx)
				if errQueue := redis.EnqueueDBBatch(bgCtx, items); errQueue != nil {
					numan_log.Warn(bgCtx).Err(errQueue).Dep(numan_log.DepRedis).PostID(input.PostID).Count(len(items)).Action(numan_log.ActionHydrate).Msg("post_likes_l2_rehydrate_batch_enqueue_failed")
				}
			}(l2Items)
		}
	}

	// ── ÉTAPE 3 : HYDRATATION EN MASSE (SPEED CACHE + DOMAINE MÉDIA) ────────

	if len(userIDsThatLiked) == 0 {
		return like_models.GetPostLikesOutput{
			PostID: input.PostID,
			Users:  make([]auth_models.UserLiteView, 0), // Prévention du `null` en JSON
		}, nil
	}

	var (
		usersLiteSlice []lite_models.UserLiteRequest
		usersOK        []bool
		onlineFlags    []bool
		wgHydrate      sync.WaitGroup
	)
	wgHydrate.Add(2)
	go func() {
		defer wgHydrate.Done()
		usersLiteSlice, usersOK = cache_service.GetUsersLiteSlice(ctx, userIDsThatLiked)
	}()
	go func() {
		defer wgHydrate.Done()
		onlineFlags = cache_service.AreUsersOnlineSlice(ctx, userIDsThatLiked)
	}()
	wgHydrate.Wait()

	avatarReqs := make([]media_service.AvatarMediaRequest, 0, len(userIDsThatLiked))
	avatarSlotByIdx := make([]int, len(userIDsThatLiked))
	for i, targetUserID := range userIDsThatLiked {
		avatarSlotByIdx[i] = -1
		if usersOK[i] && usersLiteSlice[i].ProfilePictureID > 0 {
			avatarSlotByIdx[i] = len(avatarReqs)
			avatarReqs = append(avatarReqs, media_service.AvatarMediaRequest{
				MediaID:  usersLiteSlice[i].ProfilePictureID,
				AuthorID: targetUserID,
			})
		}
	}

	var avatarViews []media_models.MediaView
	var avatarErrs []error
	if len(avatarReqs) > 0 {
		avatarViews, avatarErrs = media_service.GenerateAvatarViewsBatch(ctx, avatarReqs, input.CallerID)
	}

	hydratedUsersList := make([]auth_models.UserLiteView, 0, len(userIDsThatLiked))

	for i := range userIDsThatLiked {
		if !usersOK[i] {
			continue
		}

		var userAvatarView media_models.MediaView
		if slot := avatarSlotByIdx[i]; slot >= 0 && slot < len(avatarErrs) && avatarErrs[slot] == nil {
			userAvatarView = avatarViews[slot]
		}

		hydratedUsersList = append(hydratedUsersList, auth_models.UserLiteView{
			User:     usersLiteSlice[i],
			Avatar:   userAvatarView,
			IsOnline: onlineFlags[i],
		})
	}

	return like_models.GetPostLikesOutput{
		PostID: input.PostID,
		Users:  hydratedUsersList,
	}, nil
}
