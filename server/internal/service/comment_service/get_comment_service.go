package comment_service

import (
	"context"
	"strconv"
	"sync"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/comment_models"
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
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// ############################################################################
// # SERVICE : RÉCUPÉRATION DES COMMENTAIRES (CASCADE L1 -> L2 -> L3)
// ############################################################################

// GetComments est la fonction hybride pour récupérer les commentaires.
// Elle renvoie un tableau d'enveloppes (GetCommentOutput) pour isoler les erreurs partielles
// sans faire crasher la liste entière.
func GetComments(ctx context.Context, callerID int64, input comment_models.GetCommentsInput) ([]comment_models.GetCommentOutput, error) {
	if err := input.Validate(); err != nil {
		// Error already wrapped by comment_models.GetCommentsInput.Validate; propagate it without wrapping again.
		return nil, err
	}
	if input.Limit == 0 {
		input.Limit = 50
	}
	var finalResults []comment_models.GetCommentOutput

	// ── ÉTAPE 0 : VÉRIFICATION DES DROITS D'ACCÈS AU POST PARENT ────────────

	var postPayload post_models.PostPayload
	postPayload, errCache := object_cache_service.GetPostFromObjectCache(ctx, input.PostID)
	postInL1 := errCache == nil

	if errCache != nil {
		// FALLBACK L2 (MongoDB) : On cherche le post dans le stockage tiède
		postsFromMongo, errMongo := mongo.MongoLoadPosts(ctx, []int64{input.PostID})
		if errMongo == nil && len(postsFromMongo) > 0 {
			postPayload = postsFromMongo[0]
			if errSet := object_cache_service.SetPostInObjectCache(ctx, postPayload); errSet != nil {
				numan_log.Warn(ctx).Err(errSet).Dep(numan_log.DepRedis).PostID(postPayload.ID).Action(numan_log.ActionHydrate).Msg("comments_parent_post_l1_heal_from_l2_failed")
			} else {
				postInL1 = true
			}
		} else {
			// FALLBACK ABSOLU L3 (PostgreSQL)
			postsFromPostgres, errPg := postgres.FuncLoadPosts(ctx, []int64{input.PostID}, 1, 0)
			if errPg != nil {
				// Error already wrapped by postgres.FuncLoadPosts; propagate it without wrapping again.
				return nil, errPg
			}
			if len(postsFromPostgres) == 0 {
				return nil, numan_error.NewNotFound(numan_error.CodeNotFound, "Le post parent est introuvable ou a été supprimé.", nil)
			}

			postPayload = postsFromPostgres[0]

			// AUTO-GUÉRISON EN CASCADE (L3 -> L2 -> L1)
			go func(p post_models.PostPayload) {
				bgCtx := numan_log.DetachContext(ctx)
				if errSet := object_cache_service.SetPostInObjectCache(bgCtx, p); errSet != nil {
					numan_log.Warn(bgCtx).Err(errSet).Dep(numan_log.DepRedis).PostID(p.ID).Action(numan_log.ActionHydrate).Msg("comments_parent_post_l1_heal_from_l3_failed")
				}
				if errQueue := redis.EnqueueDB(bgCtx, p.ID, p.UserID, redis.EntityPost, redis.ActionUpdate, p, redis.TargetMongo); errQueue != nil {
					numan_log.Warn(bgCtx).Err(errQueue).Dep(numan_log.DepRedis).PostID(p.ID).Action(numan_log.ActionHydrate).Msg("comments_parent_post_l2_heal_enqueue_failed")
				}
			}(postPayload)
		}
	}

	// ⚡ MATRICE DE VISIBILITÉ EXACTE
	isAuthor := postPayload.UserID == callerID
	if !isAuthor {
		relationState := cache_service.RelationValue(ctx, postPayload.UserID, callerID)

		if postPayload.Visibility == variables.PostVisibilityDeleted || relationState == variables.RelationStateBlocked {
			return nil, numan_error.NewForbidden(numan_error.CodeForbidden, "Accès refusé.", nil) // Bloqué ou Soft-Delete
		}
		if postPayload.Visibility == variables.PostVisibilitySubcriber && relationState < variables.RelationStateFollow {
			return nil, numan_error.NewForbidden(numan_error.CodeForbidden, "Les commentaires sont réservés aux abonnés de cet utilisateur.", nil)
		}
		if postPayload.Visibility == variables.PostVisibilityFriend && relationState != variables.RelationStateFriend {
			return nil, numan_error.NewForbidden(numan_error.CodeForbidden, "Les commentaires sont réservés aux amis de cet utilisateur.", nil)
		}
		if postPayload.Visibility < variables.PostVisibilityAll || postPayload.Visibility > variables.PostVisibilityFriend {
			return nil, numan_error.NewForbidden(numan_error.CodeForbidden, "Accès refusé.", nil)
		}
	}

	// Court-circuit direct via le compteur du Post parent déjà chargé (L1/L2/L3) :
	// évite un fallback L1 ZSET -> L2 Mongo -> L3 Postgres lorsqu'un post a 0 commentaire.
	if postPayload.CommentCount <= 0 {
		return []comment_models.GetCommentOutput{}, nil
	}

	// ── ÉTAPE 1 : TENTATIVE L1 (VIP PARKING ZSET REDIS) ─────────────────────

	// On n'utilise le ZSET L1 que pour les premiers commentaires (Offset faible)
	if input.Offset < int64(variables.MaxZsetPostComment) && postInL1 {
		commentIDs, errZSet := object_cache_service.GetTopCommentIDs(ctx, input.PostID, input.Offset, input.Limit)
		if errZSet != nil {
			numan_log.Warn(ctx).Err(errZSet).Dep(numan_log.DepRedis).PostID(input.PostID).Msg("comments_zset_l1_read_failed")
		} else if len(commentIDs) > 0 {
			hydratedCommentsMap := fetchCommentsCascade(ctx, commentIDs)
			authorsMap := preloadAuthorsLiteFromMap(ctx, commentIDs, hydratedCommentsMap)
			avatarCache := preloadAuthorAvatarsBatch(ctx, callerID, authorsMap)
			finalResults = make([]comment_models.GetCommentOutput, 0, len(commentIDs))

			for _, id := range commentIDs {
				commentPayload, exists := hydratedCommentsMap[id]

				// Si introuvable en base ou Soft-Delete, on renvoie une erreur encapsulée locale
				if !exists || commentPayload.Visibility == -1 {
					finalResults = append(finalResults, comment_models.GetCommentOutput{
						CommentID: id,
						Error:     "Ce commentaire est introuvable ou a été supprimé.",
					})
				} else {
					finalResults = append(finalResults, hydrateCommentOutputFromBatch(ctx, callerID, commentPayload, authorsMap, avatarCache))
				}
			}
			return finalResults, nil // 🚀 RETOUR INSTANTANÉ L1
		}
	}

	// ── ÉTAPE 2 : TENTATIVE L2 (MONGODB) ────────────────────────────────────

	commentsFromMongo, errMongo := mongo.MongoLoadCommentsPaginated(ctx, input.PostID, input.Offset, input.Limit)
	if errMongo == nil && len(commentsFromMongo) > 0 {
		// Réhydratation L1 (objets + ZSET) en parallèle avec l'hydratation auteurs + avatars
		var (
			authorsMap  map[int64]lite_models.UserLiteRequest
			avatarCache map[int64]media_models.MediaView
			wgL2        sync.WaitGroup
		)
		wgL2.Add(2)
		go func() {
			defer wgL2.Done()
			if errSet := object_cache_service.SetCommentsInObjectCacheBatch(ctx, commentsFromMongo); errSet != nil {
				numan_log.Warn(ctx).Err(errSet).Dep(numan_log.DepRedis).PostID(input.PostID).Action(numan_log.ActionHydrate).Msg("comments_l1_heal_from_l2_failed")
			}
			if input.Offset < int64(variables.MaxZsetPostComment) {
				members := make([]redis.ZAddItem, len(commentsFromMongo))
				for i, c := range commentsFromMongo {
					members[i] = redis.ZAddItem{Score: float64(c.Score), Member: strconv.FormatInt(c.ID, 10)}
				}
				if errZSet := object_cache_service.AddCommentsToZSETBatch(ctx, []redis.ZSetCapBatchItem{{ID: input.PostID, Members: members}}); errZSet != nil {
					numan_log.Warn(ctx).Err(errZSet).Dep(numan_log.DepRedis).PostID(input.PostID).Action(numan_log.ActionHydrate).Msg("comments_zset_l1_heal_from_l2_failed")
				}
			}
		}()
		go func() {
			defer wgL2.Done()
			authorsMap = preloadAuthorsLite(ctx, commentsFromMongo)
			avatarCache = preloadAuthorAvatarsBatch(ctx, callerID, authorsMap)
		}()
		wgL2.Wait()

		finalResults = make([]comment_models.GetCommentOutput, 0, len(commentsFromMongo))
		for _, commentPayload := range commentsFromMongo {
			finalResults = append(finalResults, hydrateCommentOutputFromBatch(ctx, callerID, commentPayload, authorsMap, avatarCache))
		}
		return finalResults, nil // 🚀 RETOUR RAPIDE L2
	}

	// ── ÉTAPE 3 : TENTATIVE L3 (POSTGRESQL - SOURCE DE VÉRITÉ) ──────────────

	if input.Offset == 0 || input.AfterID != nil {
		commentsFromPostgres, errPg := postgres.FuncLoadCommentsKeyset(ctx, input.PostID, input.AfterScore, input.AfterCreatedAt, input.AfterID, input.Limit)
		if errPg != nil {
			// Error already wrapped by postgres.FuncLoadCommentsKeyset; propagate it without wrapping again.
			return nil, errPg
		}

		var (
			authorsMap  map[int64]lite_models.UserLiteRequest
			avatarCache map[int64]media_models.MediaView
		)
		if len(commentsFromPostgres) > 0 {
			// Réhydratation ZSET L1 en parallèle avec l'hydratation auteurs + avatars ; objets L1 & L2 Mongo en async
			members := make([]redis.ZAddItem, len(commentsFromPostgres))
			l2Items := make([]redis.EnqueueItem, len(commentsFromPostgres))
			for i, c := range commentsFromPostgres {
				members[i] = redis.ZAddItem{Score: float64(c.Score), Member: strconv.FormatInt(c.ID, 10)}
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
					numan_log.Warn(bgCtx).Err(errSet).Dep(numan_log.DepRedis).PostID(input.PostID).Action(numan_log.ActionHydrate).Msg("comments_l1_heal_from_l3_failed")
				}
				if errQueue := redis.EnqueueDBBatch(bgCtx, items); errQueue != nil {
					numan_log.Warn(bgCtx).Err(errQueue).Dep(numan_log.DepRedis).PostID(input.PostID).Action(numan_log.ActionHydrate).Msg("comments_l2_heal_batch_enqueue_failed")
				}
			}(commentsFromPostgres, l2Items)

			var wgL3 sync.WaitGroup
			wgL3.Add(2)
			go func() {
				defer wgL3.Done()
				if errZSet := object_cache_service.AddCommentsToZSETBatch(ctx, []redis.ZSetCapBatchItem{{ID: input.PostID, Members: members}}); errZSet != nil {
					numan_log.Warn(ctx).Err(errZSet).Dep(numan_log.DepRedis).PostID(input.PostID).Action(numan_log.ActionHydrate).Msg("comments_zset_l1_heal_from_l3_failed")
				}
			}()
			go func() {
				defer wgL3.Done()
				authorsMap = preloadAuthorsLite(ctx, commentsFromPostgres)
				avatarCache = preloadAuthorAvatarsBatch(ctx, callerID, authorsMap)
			}()
			wgL3.Wait()
		}

		finalResults = make([]comment_models.GetCommentOutput, 0, len(commentsFromPostgres))
		for _, commentPayload := range commentsFromPostgres {
			finalResults = append(finalResults, hydrateCommentOutputFromBatch(ctx, callerID, commentPayload, authorsMap, avatarCache))
		}
		return finalResults, nil
	}

	// Aucun commentaire trouvé
	return []comment_models.GetCommentOutput{}, nil
}

// GetCommentsBatchForVisiblePosts charge en batch L1 (1 ZRevRangeBatch + 1 GetMany commentaires + 1 GetMany auteurs)
// les top commentaires d'un lot de posts déjà autorisés. Retourne nil pour un post dont le ZSET L1 est vide
// afin que l'appelant puisse déclencher le fallback L2/L3 si CommentCount > 0.
func GetCommentsBatchForVisiblePosts(ctx context.Context, callerID int64, postIDs []int64, limit int64) map[int64][]comment_models.GetCommentOutput {
	return GetCommentsBatchForVisiblePostsWithAuthors(ctx, callerID, postIDs, limit, nil)
}

// PreloadTopCommentRawIDsBatch lit en 1 seul pipeline L1 les IDs bruts des top commentaires
// d'un lot de posts candidats afin de recouvrir ce RTT avec la vague 1 de post_service.
func PreloadTopCommentRawIDsBatch(ctx context.Context, postIDs []int64, limit int64) [][]string {
	if len(postIDs) == 0 || limit <= 0 || redis.PostComments == nil || !redis.PostComments.IsReady() {
		return nil
	}
	if len(postIDs) == 1 {
		rawIDs, err := redis.PostComments.ZRevRange(ctx, postIDs[0], 0, limit-1)
		if err != nil {
			return nil
		}
		return [][]string{rawIDs}
	}
	rawLists, err := redis.PostComments.ZRevRangeBatchInt64(ctx, postIDs, 0, limit-1)
	if err != nil {
		return nil
	}
	return rawLists
}

// HydrateCommentsFromRawIDsWithAvatarReady hydrate les commentaires L1 à partir de listes d'IDs bruts
// déjà lues en vague 1, en réutilisant les auteurs et (via avatarReady) les avatars déjà résolus.
func HydrateCommentsFromRawIDsWithAvatarReady(
	ctx context.Context,
	callerID int64,
	postIDs []int64,
	rawLists [][]string,
	preloadedAuthors map[int64]lite_models.UserLiteRequest,
	avatarReady func() map[int64]media_models.MediaView,
) map[int64][]comment_models.GetCommentOutput {
	return HydrateCommentsFromRawIDsWithPreloadedL1(ctx, callerID, postIDs, rawLists, nil, preloadedAuthors, avatarReady)
}

// HydrateCommentsFromRawIDsWithPreloadedL1 hydrate les commentaires L1 en réutilisant optionnellement
// des payloads MsgPack déjà chargés dans un RTT composite (ex: self-profile L1 fast-path) afin d'éviter
// tout MGET Redis redondant sur Comments. Les IDs absents retombent sur fetchCommentsCascade (L1->L2->L3).
func HydrateCommentsFromRawIDsWithPreloadedL1(
	ctx context.Context,
	callerID int64,
	postIDs []int64,
	rawLists [][]string,
	preloadedRawComments map[int64]string,
	preloadedAuthors map[int64]lite_models.UserLiteRequest,
	avatarReady func() map[int64]media_models.MediaView,
) map[int64][]comment_models.GetCommentOutput {
	result := make(map[int64][]comment_models.GetCommentOutput, len(postIDs))
	if len(postIDs) == 0 || len(rawLists) != len(postIDs) {
		return result
	}

	totalRaw := 0
	nonEmptyPosts := 0
	for _, rawIDs := range rawLists {
		if len(rawIDs) > 0 {
			totalRaw += len(rawIDs)
			nonEmptyPosts++
		}
	}
	if totalRaw == 0 {
		return result
	}

	type postCommentSpan struct {
		postID int64
		start  int
		end    int
	}
	spans := make([]postCommentSpan, 0, nonEmptyPosts)
	flatIDs := make([]int64, 0, totalRaw)
	for i, rawIDs := range rawLists {
		if len(rawIDs) == 0 {
			continue
		}
		start := len(flatIDs)
		for _, s := range rawIDs {
			if cid, err := strconv.ParseInt(s, 10, 64); err == nil {
				flatIDs = append(flatIDs, cid)
			}
		}
		if len(flatIDs) > start {
			spans = append(spans, postCommentSpan{postID: postIDs[i], start: start, end: len(flatIDs)})
		}
	}
	if len(flatIDs) == 0 {
		return result
	}

	var hydratedCommentsMap map[int64]comment_models.CommentPayload
	if len(preloadedRawComments) > 0 {
		hydratedCommentsMap = make(map[int64]comment_models.CommentPayload, len(flatIDs))
		var missingIDs []int64
		for _, cid := range flatIDs {
			if _, already := hydratedCommentsMap[cid]; already {
				continue
			}
			if raw, ok := preloadedRawComments[cid]; ok && len(raw) > 0 {
				var cp comment_models.CommentPayload
				if errUn := redis.UnmarshalMsgPackString(raw, &cp); errUn == nil && cp.ID != 0 {
					hydratedCommentsMap[cid] = cp
					continue
				}
			}
			missingIDs = append(missingIDs, cid)
		}
		if len(missingIDs) > 0 {
			fallbackMap := fetchCommentsCascade(ctx, missingIDs)
			for cid, cp := range fallbackMap {
				hydratedCommentsMap[cid] = cp
			}
		}
	} else {
		hydratedCommentsMap = fetchCommentsCascade(ctx, flatIDs)
	}

	authorsMap := preloadAuthorsLiteFromMap(ctx, flatIDs, hydratedCommentsMap, preloadedAuthors)
	var preloadedAvatars map[int64]media_models.MediaView
	if avatarReady != nil {
		preloadedAvatars = avatarReady()
	}
	avatarCache := preloadAuthorAvatarsBatchForComments(ctx, callerID, flatIDs, hydratedCommentsMap, authorsMap, preloadedAvatars)

	// Un seul backing array pour toutes les enveloppes commentaires de la page.
	outSlab := make([]comment_models.GetCommentOutput, len(flatIDs))
	for _, sp := range spans {
		out := outSlab[sp.start:sp.start:sp.end]
		for _, cid := range flatIDs[sp.start:sp.end] {
			commentPayload, exists := hydratedCommentsMap[cid]
			if !exists || commentPayload.Visibility == -1 {
				out = append(out, comment_models.GetCommentOutput{
					CommentID: cid,
					Error:     "Ce commentaire est introuvable ou a été supprimé.",
				})
			} else {
				out = append(out, hydrateCommentOutputFromBatch(ctx, callerID, commentPayload, authorsMap, avatarCache))
			}
		}
		result[sp.postID] = out
	}

	return result
}

// GetCommentsBatchForVisiblePostsWithAuthors est la variante de GetCommentsBatchForVisiblePosts
// réutilisant une map d'auteurs déjà préchargée par l'appelant pour éviter un MGET Redis redondant.
func GetCommentsBatchForVisiblePostsWithAuthors(ctx context.Context, callerID int64, postIDs []int64, limit int64, preloadedAuthors map[int64]lite_models.UserLiteRequest) map[int64][]comment_models.GetCommentOutput {
	rawLists := PreloadTopCommentRawIDsBatch(ctx, postIDs, limit)
	if len(rawLists) == 0 {
		return make(map[int64][]comment_models.GetCommentOutput, len(postIDs))
	}
	return HydrateCommentsFromRawIDsWithAvatarReady(ctx, callerID, postIDs, rawLists, preloadedAuthors, nil)
}

// GetCommentsBatchFallbackForVisiblePostsWithAuthors résout en lot les top commentaires des posts
// déjà autorisés (visibilité + relation déjà validées par l'appelant) dont le ZSET L1 est absent :
// 1 agrégation MongoDB ($topN) pour tout le lot, fallback PostgreSQL sans re-vérifier le post parent
// pour les seuls posts restants, réhydratation L1 en pipeline (objets + ZSETs) et hydratation groupée
// des auteurs/avatars.
func GetCommentsBatchFallbackForVisiblePostsWithAuthors(
	ctx context.Context,
	callerID int64,
	postIDs []int64,
	limit int64,
	preloadedAuthors map[int64]lite_models.UserLiteRequest,
	preloadedAvatars ...map[int64]media_models.MediaView,
) (map[int64][]comment_models.GetCommentOutput, error) {
	var avatarReady func() map[int64]media_models.MediaView
	if len(preloadedAvatars) > 0 && preloadedAvatars[0] != nil {
		av := preloadedAvatars[0]
		avatarReady = func() map[int64]media_models.MediaView { return av }
	}
	return GetCommentsBatchFallbackForVisiblePostsWithAvatarReady(ctx, callerID, postIDs, limit, preloadedAuthors, avatarReady)
}

// GetCommentsBatchFallbackForVisiblePostsWithAvatarReady exécute le fallback batch L2/L3 des commentaires
// en parallèle de la résolution des avatars de posts, et attend avatarReady uniquement juste avant
// l'hydratation des avatars d'auteurs de commentaires.
func GetCommentsBatchFallbackForVisiblePostsWithAvatarReady(
	ctx context.Context,
	callerID int64,
	postIDs []int64,
	limit int64,
	preloadedAuthors map[int64]lite_models.UserLiteRequest,
	avatarReady func() map[int64]media_models.MediaView,
) (map[int64][]comment_models.GetCommentOutput, error) {
	result := make(map[int64][]comment_models.GetCommentOutput, len(postIDs))
	if len(postIDs) == 0 || limit <= 0 {
		return result, nil
	}

	rawByPost := make(map[int64][]comment_models.CommentPayload, len(postIDs))

	// ── ÉTAPE 1 : 1 AGRÉGATION MONGODB L2 POUR TOUT LE LOT ──────────────────
	if mongoByPost, errMongo := mongo.MongoLoadTopCommentsByPosts(ctx, postIDs, limit); errMongo == nil {
		for pid, list := range mongoByPost {
			if len(list) > 0 {
				rawByPost[pid] = list
			}
		}
	}

	// ── ÉTAPE 2 : FALLBACK L3 POSTGRESQL EN 1 SEULE REQUÊTE BATCH (ROW_NUMBER) ─
	var missingPGPostIDs []int64
	for _, pid := range postIDs {
		if len(rawByPost[pid]) == 0 {
			missingPGPostIDs = append(missingPGPostIDs, pid)
		}
	}

	var pgHealed []comment_models.CommentPayload
	if len(missingPGPostIDs) > 0 {
		pgByPost, errPg := postgres.FuncLoadTopCommentsByPostsBatch(ctx, missingPGPostIDs, limit)
		if errPg != nil {
			return nil, errPg
		}
		for pid, comments := range pgByPost {
			if len(comments) > 0 {
				rawByPost[pid] = comments
				pgHealed = append(pgHealed, comments...)
			}
		}
	}

	if len(rawByPost) == 0 {
		return result, nil
	}

	// ── ÉTAPE 3 : RÉHYDRATATION L1 EN PIPELINE + L2 ASYNC (PG) ──────────────
	totalComments := 0
	for _, list := range rawByPost {
		totalComments += len(list)
	}
	allComments := make([]comment_models.CommentPayload, 0, totalComments)
	allCommentIDs := make([]int64, 0, totalComments)
	hydratedCommentsMap := make(map[int64]comment_models.CommentPayload, totalComments)
	zsetBatch := make([]redis.ZSetCapBatchItem, 0, len(rawByPost))

	for pid, list := range rawByPost {
		members := make([]redis.ZAddItem, 0, len(list))
		for _, c := range list {
			allComments = append(allComments, c)
			allCommentIDs = append(allCommentIDs, c.ID)
			hydratedCommentsMap[c.ID] = c
			members = append(members, redis.ZAddItem{
				Score:  float64(c.Score),
				Member: strconv.FormatInt(c.ID, 10),
			})
		}
		if len(members) > 0 {
			zsetBatch = append(zsetBatch, redis.ZSetCapBatchItem{
				ID:      pid,
				Members: members,
			})
		}
	}

	if len(pgHealed) > 0 {
		l2Items := make([]redis.EnqueueItem, 0, len(pgHealed))
		for _, c := range pgHealed {
			l2Items = append(l2Items, redis.EnqueueItem{
				ID:           c.ID,
				PartitionKey: c.PostID,
				Entity:       redis.EntityComment,
				Action:       redis.ActionUpdate,
				Data:         c,
				Target:       redis.TargetMongo,
			})
		}
		go func(items []redis.EnqueueItem) {
			bgCtx := numan_log.DetachContext(ctx)
			if errQ := redis.EnqueueDBBatch(bgCtx, items); errQ != nil {
				numan_log.Warn(bgCtx).Err(errQ).Dep(numan_log.DepRedis).Action(numan_log.ActionHydrate).Msg("comments_batch_l2_heal_enqueue_failed")
			}
		}(l2Items)
	}

	// ── ÉTAPE 3 & 4 EN PARALLÈLE : RÉHYDRATATION L1 + HYDRATATION AUTEURS/AVATARS ──
	var (
		authorsMap  map[int64]lite_models.UserLiteRequest
		avatarCache map[int64]media_models.MediaView
		wgHeal      sync.WaitGroup
	)
	wgHeal.Add(2)
	go func() {
		defer wgHeal.Done()
		if len(allComments) > 0 {
			if errSet := object_cache_service.SetCommentsInObjectCacheBatch(ctx, allComments); errSet != nil {
				numan_log.Warn(ctx).Err(errSet).Dep(numan_log.DepRedis).Action(numan_log.ActionHydrate).Msg("comments_batch_l1_heal_failed")
			}
		}
		if len(zsetBatch) > 0 {
			if errZSet := object_cache_service.AddCommentsToZSETBatch(ctx, zsetBatch); errZSet != nil {
				numan_log.Warn(ctx).Err(errZSet).Dep(numan_log.DepRedis).Action(numan_log.ActionHydrate).Msg("comments_batch_zset_l1_heal_failed")
			}
		}
	}()
	go func() {
		defer wgHeal.Done()
		authorsMap = preloadAuthorsLiteFromMap(ctx, allCommentIDs, hydratedCommentsMap, preloadedAuthors)
		var existingAvatars map[int64]media_models.MediaView
		if avatarReady != nil {
			existingAvatars = avatarReady()
		}
		avatarCache = preloadAuthorAvatarsBatchForComments(ctx, callerID, allCommentIDs, hydratedCommentsMap, authorsMap, existingAvatars)
	}()
	wgHeal.Wait()

	for pid, list := range rawByPost {
		out := make([]comment_models.GetCommentOutput, 0, len(list))
		for _, c := range list {
			out = append(out, hydrateCommentOutputFromBatch(ctx, callerID, c, authorsMap, avatarCache))
		}
		result[pid] = out
	}

	return result, nil
}
