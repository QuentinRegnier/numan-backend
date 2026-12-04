package like_service

import (
	"context"
	"net/http"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/comment_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/mongo"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
)

// ############################################################################
// # UTILITAIRES D'HYDRATATION : DOMAINE LIKES
// ############################################################################

// getCommentCascade est le fallback local ultra-rapide pour hydrater l'objet métier.
// Utilisé avant de traiter un like de commentaire pour s'assurer que le parent n'a pas été supprimé.
func getCommentCascade(ctx context.Context, commentID int64) (comment_models.CommentPayload, error) {

	// ── ÉTAPE 1 : TENTATIVE L1 (RAM OBJECT CACHE) ───────────────────────────
	if commentPayload, errCache := object_cache_service.GetCommentFromObjectCache(ctx, commentID); errCache == nil {
		return commentPayload, nil
	}

	// ── ÉTAPE 2 : TENTATIVE L2 (MONGODB WARM STORAGE) ───────────────────────
	commentsFromMongo, errMongo := mongo.MongoLoadComments(ctx, []int64{commentID})
	if errMongo == nil && len(commentsFromMongo) > 0 {
		if errSet := object_cache_service.SetCommentInObjectCache(ctx, commentsFromMongo[0]); errSet != nil {
			numan_log.Warn(ctx).Err(errSet).Int64("comment_id", commentID).Msg("Échec de la réhydratation L1 du commentaire depuis L2")
		}
		return commentsFromMongo[0], nil
	}

	// ── ÉTAPE 3 : TENTATIVE L3 (POSTGRESQL COLD STORAGE) ────────────────────
	commentFromPostgres, errPg := postgres.FuncGetComment(ctx, commentID)
	if errPg != nil {
		if appErr, ok := numan_error.AsAppError(errPg); !ok || appErr.HTTPStatus >= http.StatusInternalServerError {
			numan_log.Error(ctx).Err(errPg).Int64("comment_id", commentID).Msg("Erreur L3 lors de la récupération du commentaire en cascade")
		}
		// Error already wrapped by postgres.FuncGetComment; propagate it without wrapping again.
		return comment_models.CommentPayload{}, errPg
	}

	if commentFromPostgres.ID != 0 {
		// AUTO-GUÉRISON L1 (Synchrone)
		if errSet := object_cache_service.SetCommentInObjectCache(ctx, commentFromPostgres); errSet != nil {
			numan_log.Warn(ctx).Err(errSet).Int64("comment_id", commentID).Msg("Échec de la réhydratation L1 du commentaire depuis L3")
		}

		// AUTO-GUÉRISON L2 (Asynchrone via Worker Mongo)
		go func(c comment_models.CommentPayload) {
			bgCtx := context.Background()
			if errQueue := redis.EnqueueDB(bgCtx, c.ID, c.PostID, redis.EntityComment, redis.ActionUpdate, c, redis.TargetMongo); errQueue != nil {
				numan_log.Warn(bgCtx).Err(errQueue).Int64("comment_id", c.ID).Msg("Échec de la réhydratation L2 du commentaire depuis L3")
			}
		}(commentFromPostgres)

		return commentFromPostgres, nil
	}

	return comment_models.CommentPayload{}, numan_error.NewNotFound(numan_error.CodeNotFound, "Commentaire introuvable ou supprimé.", nil)
}
