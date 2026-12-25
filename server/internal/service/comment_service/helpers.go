package comment_service

import (
	"context"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/comment_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/media_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/mongo"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/media_service"
)

// ############################################################################
// # HELPERS : FONCTIONS D'AIDE (HYDRATATION ET CASCADE)
// ############################################################################

// hydrateCommentOutput assemble l'output final du commentaire à partir des empreintes auteurs déjà chargées en batch.
func hydrateCommentOutputFromBatch(
	ctx context.Context,
	callerID int64,
	commentPayload comment_models.CommentPayload,
	authorsMap map[int64]lite_models.UserLiteRequest,
	avatarCache map[int64]media_models.MediaView,
) comment_models.GetCommentOutput {
	var avatarView media_models.MediaView // Zéro-valeur par défaut (pas de pointeur)
	var authorUsername string

	if authorLite, ok := authorsMap[commentPayload.UserID]; ok {
		authorUsername = authorLite.Username

		if authorLite.ProfilePictureID > 0 {
			if cachedAvatar, hit := avatarCache[authorLite.ID]; hit {
				avatarView = cachedAvatar
			} else if view, errMedia := media_service.GenerateMediaViewCascade(ctx, authorLite.ProfilePictureID, authorLite.ID, 0, callerID); errMedia == nil {
				avatarView = view
				avatarCache[authorLite.ID] = view
			}
		}
	}

	return comment_models.GetCommentOutput{
		CommentID:      commentPayload.ID,
		Data:           commentPayload,
		AuthorUsername: authorUsername,
		AuthorAvatar:   avatarView, // Composition par valeur
	}
}

// preloadAuthorAvatarsBatch résout en 1 seul batch (L1 MGET -> L2 MongoDB -> L3 PostgreSQL parallèle)
// tous les avatars des auteurs présents dans authorsMap, y compris les absences (valeur zéro mémorisée)
// afin que hydrateCommentOutputFromBatch ne déclenche jamais de N+1 vers Mongo/Postgres.
func preloadAuthorAvatarsBatch(ctx context.Context, callerID int64, authorsMap map[int64]lite_models.UserLiteRequest) map[int64]media_models.MediaView {
	avatarCache := make(map[int64]media_models.MediaView, len(authorsMap))
	if len(authorsMap) == 0 {
		return avatarCache
	}
	reqs := make([]media_service.AvatarMediaRequest, 0, len(authorsMap))
	authorIDs := make([]int64, 0, len(authorsMap))
	for aid, author := range authorsMap {
		if author.ProfilePictureID > 0 {
			authorIDs = append(authorIDs, aid)
			reqs = append(reqs, media_service.AvatarMediaRequest{
				MediaID:  author.ProfilePictureID,
				AuthorID: aid,
			})
		}
	}
	if len(reqs) == 0 {
		return avatarCache
	}
	views, errs := media_service.GenerateAvatarViewsBatch(ctx, reqs, callerID)
	for i, aid := range authorIDs {
		if i < len(errs) && errs[i] == nil {
			avatarCache[aid] = views[i]
		} else {
			// Mémorise l'absence pour empêcher tout fallback unitaire répété.
			avatarCache[aid] = media_models.MediaView{}
		}
	}
	return avatarCache
}

// preloadAuthorAvatarsBatchForComments ne résout en batch que les avatars des auteurs
// effectivement présents dans les commentaires visibles et absents de preloadedAvatars.
func preloadAuthorAvatarsBatchForComments(
	ctx context.Context,
	callerID int64,
	commentIDs []int64,
	commentsMap map[int64]comment_models.CommentPayload,
	authorsMap map[int64]lite_models.UserLiteRequest,
	preloadedAvatars map[int64]media_models.MediaView,
) map[int64]media_models.MediaView {
	avatarCache := make(map[int64]media_models.MediaView, len(preloadedAvatars)+len(commentIDs))
	for aid, view := range preloadedAvatars {
		avatarCache[aid] = view
	}
	if len(authorsMap) == 0 || len(commentIDs) == 0 {
		return avatarCache
	}

	reqs := make([]media_service.AvatarMediaRequest, 0, len(commentIDs))
	authorIDs := make([]int64, 0, len(commentIDs))
	seen := make(map[int64]struct{}, len(commentIDs))
	for _, cid := range commentIDs {
		cp, exists := commentsMap[cid]
		if !exists || cp.Visibility == -1 || cp.UserID <= 0 {
			continue
		}
		aid := cp.UserID
		if _, already := avatarCache[aid]; already {
			continue
		}
		if _, dup := seen[aid]; dup {
			continue
		}
		seen[aid] = struct{}{}
		author, hasAuthor := authorsMap[aid]
		if !hasAuthor || author.ProfilePictureID <= 0 {
			continue
		}
		authorIDs = append(authorIDs, aid)
		reqs = append(reqs, media_service.AvatarMediaRequest{
			MediaID:  author.ProfilePictureID,
			AuthorID: aid,
		})
	}
	if len(reqs) == 0 {
		return avatarCache
	}
	views, errs := media_service.GenerateAvatarViewsBatch(ctx, reqs, callerID)
	for i, aid := range authorIDs {
		if i < len(errs) && errs[i] == nil {
			avatarCache[aid] = views[i]
		} else {
			avatarCache[aid] = media_models.MediaView{}
		}
	}
	return avatarCache
}

// preloadAuthorsLite charge les identités minimales (Username + ProfilePictureID) des auteurs uniques
// d'un lot de commentaires en cascade batch légère (sans charger UserSettings ni PasswordHash).
func preloadAuthorsLite(ctx context.Context, payloads []comment_models.CommentPayload) map[int64]lite_models.UserLiteRequest {
	if len(payloads) == 0 {
		return nil
	}
	uniqueIDs := make([]int64, 0, len(payloads))
	seen := make(map[int64]struct{}, len(payloads))
	for i := range payloads {
		uid := payloads[i].UserID
		if uid <= 0 {
			continue
		}
		if _, dup := seen[uid]; dup {
			continue
		}
		seen[uid] = struct{}{}
		uniqueIDs = append(uniqueIDs, uid)
	}
	if len(uniqueIDs) == 0 {
		return nil
	}
	identities, okFlags := cache_service.GetUsersIdentitySlice(ctx, uniqueIDs)
	authors := make(map[int64]lite_models.UserLiteRequest, len(uniqueIDs))
	for i, uid := range uniqueIDs {
		if okFlags[i] {
			authors[uid] = lite_models.UserLiteRequest{
				ID:               identities[i].ID,
				Username:         identities[i].Username,
				ProfilePictureID: identities[i].ProfilePictureID,
			}
		}
	}
	return authors
}

// preloadAuthorsLiteFromMap charge les identités minimales (Username + ProfilePictureID) des auteurs uniques
// des commentaires valides d'une map en cascade batch légère, en réutilisant preloadedAuthors.
func preloadAuthorsLiteFromMap(ctx context.Context, commentIDs []int64, commentsMap map[int64]comment_models.CommentPayload, preloadedAuthors ...map[int64]lite_models.UserLiteRequest) map[int64]lite_models.UserLiteRequest {
	if len(commentsMap) == 0 {
		return nil
	}
	var existing map[int64]lite_models.UserLiteRequest
	if len(preloadedAuthors) > 0 {
		existing = preloadedAuthors[0]
	}

	uniqueIDs := make([]int64, 0, len(commentsMap))
	seen := make(map[int64]struct{}, len(commentsMap))
	for _, id := range commentIDs {
		cp, exists := commentsMap[id]
		if !exists || cp.Visibility == -1 || cp.UserID <= 0 {
			continue
		}
		if existing != nil {
			if _, ok := existing[cp.UserID]; ok {
				continue
			}
		}
		if _, dup := seen[cp.UserID]; dup {
			continue
		}
		seen[cp.UserID] = struct{}{}
		uniqueIDs = append(uniqueIDs, cp.UserID)
	}
	if len(uniqueIDs) == 0 {
		return existing
	}
	identities, okFlags := cache_service.GetUsersIdentitySlice(ctx, uniqueIDs)
	merged := make(map[int64]lite_models.UserLiteRequest, len(existing)+len(uniqueIDs))
	for k, v := range existing {
		merged[k] = v
	}
	for i, uid := range uniqueIDs {
		if okFlags[i] {
			merged[uid] = lite_models.UserLiteRequest{
				ID:               identities[i].ID,
				Username:         identities[i].Username,
				ProfilePictureID: identities[i].ProfilePictureID,
			}
		}
	}
	return merged
}

// fetchCommentsCascade gère l'hydratation L1 -> L2 -> L3 pour un lot (batch) d'IDs.
// Il garantit que chaque commentaire manquant en RAM remonte depuis les disques froids.
func fetchCommentsCascade(ctx context.Context, commentIDs []int64) map[int64]comment_models.CommentPayload {
	if len(commentIDs) == 0 {
		return make(map[int64]comment_models.CommentPayload)
	}

	// ── ÉTAPE 1 : OBJECT CACHE LFU (REDIS - 1 SEUL RTT MGET/PIPELINE) ───────

	commentsMap, missingFromL1, errBatch := object_cache_service.GetCommentsFromObjectCacheBatch(ctx, commentIDs)
	if errBatch != nil {
		commentsMap = make(map[int64]comment_models.CommentPayload, len(commentIDs))
		missingFromL1 = commentIDs
	}

	if len(missingFromL1) == 0 {
		return commentsMap // Tout était en RAM !
	}

	// ── ÉTAPE 2 : WARM STORAGE (MONGODB) ────────────────────────────────────

	var missingFromL2 []int64
	commentsFromMongo, errMongo := mongo.MongoLoadComments(ctx, missingFromL1)

	if errMongo == nil {
		for _, commentPayload := range commentsFromMongo {
			commentsMap[commentPayload.ID] = commentPayload
		}
		if len(commentsFromMongo) > 0 {
			if errSet := object_cache_service.SetCommentsInObjectCacheBatch(ctx, commentsFromMongo); errSet != nil {
				numan_log.Warn(ctx).Err(errSet).Dep(numan_log.DepRedis).Count(len(commentsFromMongo)).Action(numan_log.ActionHydrate).Msg("comments_l1_heal_from_l2_failed")
			}
		}
	} else if appErr, ok := numan_error.AsAppError(errMongo); !ok || appErr.Code != numan_error.CodeNotFound {
		numan_log.Warn(ctx).Err(errMongo).Dep(numan_log.DepMongo).Msg("comments_cascade_l2_read_failed")
	}

	// Identification des restes
	for _, id := range missingFromL1 {
		if _, exists := commentsMap[id]; !exists {
			missingFromL2 = append(missingFromL2, id)
		}
	}

	if len(missingFromL2) == 0 {
		return commentsMap
	}

	// ── ÉTAPE 3 : COLD STORAGE (POSTGRESQL BATCH ANY($1)) ───────────────────

	var pgHealed []comment_models.CommentPayload
	if len(missingFromL2) > 1 {
		if pgComments, errPg := postgres.FuncLoadCommentsByIDs(ctx, missingFromL2); errPg == nil {
			for _, commentPayload := range pgComments {
				commentsMap[commentPayload.ID] = commentPayload
				pgHealed = append(pgHealed, commentPayload)
			}
		} else {
			for _, id := range missingFromL2 {
				if commentPayload, errUnit := postgres.FuncGetComment(ctx, id); errUnit == nil {
					commentsMap[commentPayload.ID] = commentPayload
					pgHealed = append(pgHealed, commentPayload)
				} else {
					numan_log.Error(ctx).Err(errUnit).Dep(numan_log.DepPostgres).CommentID(id).Msg("comment_l3_fetch_failed")
				}
			}
		}
	} else {
		if commentPayload, errPg := postgres.FuncGetComment(ctx, missingFromL2[0]); errPg == nil {
			commentsMap[commentPayload.ID] = commentPayload
			pgHealed = append(pgHealed, commentPayload)
		} else {
			numan_log.Error(ctx).Err(errPg).Dep(numan_log.DepPostgres).CommentID(missingFromL2[0]).Msg("comment_l3_fetch_failed")
		}
	}

	if len(pgHealed) > 0 {
		l2Items := make([]redis.EnqueueItem, len(pgHealed))
		for i, c := range pgHealed {
			l2Items[i] = redis.EnqueueItem{
				ID:           c.ID,
				PartitionKey: c.PostID,
				Entity:       redis.EntityComment,
				Action:       redis.ActionUpdate,
				Data:         c,
				Target:       redis.TargetMongo,
			}
		}
		go func(comments []comment_models.CommentPayload, items []redis.EnqueueItem) {
			bgCtx := numan_log.DetachContext(ctx)
			if errSet := object_cache_service.SetCommentsInObjectCacheBatch(bgCtx, comments); errSet != nil {
				numan_log.Warn(bgCtx).Err(errSet).Dep(numan_log.DepRedis).Count(len(comments)).Action(numan_log.ActionHydrate).Msg("comments_l1_heal_from_l3_failed")
			}
			if errQueue := redis.EnqueueDBBatch(bgCtx, items); errQueue != nil {
				numan_log.Warn(bgCtx).Err(errQueue).Dep(numan_log.DepRedis).Count(len(items)).Action(numan_log.ActionHydrate).Msg("comments_l2_heal_batch_enqueue_failed")
			}
		}(pgHealed, l2Items)
	}

	return commentsMap
}
