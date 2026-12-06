package security_service

import (
	"context"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/comment_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/mongo"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// ############################################################################
// # SERVICE DE SÉCURITÉ : DROITS DE PROPRIÉTÉ D'UN COMMENTAIRE
// ############################################################################

// LeftComment récupère un commentaire complet (L1 -> L2 -> L3) et vérifie
// que l'utilisateur appelant en est bien l'auteur légitime.
func LeftComment(ctx context.Context, commentID int64, userID int64) (comment_models.CommentPayload, error) {
	var commentPayload comment_models.CommentPayload
	var isCommentFound bool

	// ── ÉTAPE 1 : TENTATIVE L1 (OBJECT CACHE - LFU) ─────────────────────────

	if cachedComment, errCache := object_cache_service.GetCommentFromObjectCache(ctx, commentID); errCache == nil && cachedComment.ID != 0 {
		commentPayload = cachedComment
		isCommentFound = true
	} else {

		// ── ÉTAPE 2 : TENTATIVE L2 (MONGODB WARM STORAGE) ───────────────────

		mongoCommentsList, errMongo := mongo.MongoLoadComments(ctx, []int64{commentID})
		if errMongo == nil && len(mongoCommentsList) > 0 {
			commentPayload = mongoCommentsList[0]
			isCommentFound = true

			// AUTO-GUÉRISON L1 (Immédiat en RAM)
			if errSet := object_cache_service.SetCommentInObjectCache(ctx, commentPayload); errSet != nil {
				numan_log.Warn(ctx).Err(errSet).Dep(numan_log.DepRedis).CommentID(commentPayload.ID).Action(numan_log.ActionHydrate).Msg("left_comment_l1_heal_from_l2_failed")
			}

		} else {

			// ── ÉTAPE 3 : FALLBACK ABSOLU L3 (POSTGRESQL COLD STORAGE) ──────

			pgComment, errPg := postgres.FuncGetComment(ctx, commentID)
			if errPg != nil {
				// Error already wrapped by FuncGetComment; propagate it without wrapping again.
				return comment_models.CommentPayload{}, errPg
			}

			if pgComment.ID != 0 {
				commentPayload = pgComment
				isCommentFound = true

				// AUTO-GUÉRISON L1 (Immédiat en RAM)
				if errSet := object_cache_service.SetCommentInObjectCache(ctx, commentPayload); errSet != nil {
					numan_log.Warn(ctx).Err(errSet).Dep(numan_log.DepRedis).CommentID(commentPayload.ID).Action(numan_log.ActionHydrate).Msg("left_comment_l1_heal_from_l3_failed")
				}

				// AUTO-GUÉRISON L2 (Asynchrone via Worker Mongo)
				go func(c comment_models.CommentPayload) {
					backgroundCtx := numan_log.DetachContext(ctx)
					// PartitionKey = PostID pour grouper contextuellement les commentaires
					if errQueue := redis.EnqueueDB(backgroundCtx, c.ID, c.PostID, redis.EntityComment, redis.ActionUpdate, c, redis.TargetMongo); errQueue != nil {
						numan_log.Warn(backgroundCtx).Err(errQueue).Dep(numan_log.DepRedis).CommentID(c.ID).Action(numan_log.ActionHydrate).Msg("left_comment_l2_heal_enqueue_failed")
					}
				}(commentPayload)
			}
		}
	}

	// ── ÉTAPE 4 : VÉRIFICATION DES RÈGLES DE SÉCURITÉ ───────────────────────

	if !isCommentFound || commentPayload.Visibility == variables.CommentVisibilitySoftDelete {
		// Furtivité absolue (Soft Delete)
		return comment_models.CommentPayload{}, numan_error.NewNotFound(numan_error.CodeNotFound, "Commentaire introuvable ou supprimé.", nil)
	}

	if commentPayload.UserID != userID {
		return comment_models.CommentPayload{}, numan_error.NewForbidden(numan_error.CodeForbidden, "Vous n'êtes pas autorisé à réaliser cette action sur ce commentaire.", nil)
	}

	return commentPayload, nil
}
