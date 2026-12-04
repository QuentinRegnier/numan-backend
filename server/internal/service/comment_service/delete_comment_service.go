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
	"github.com/QuentinRegnier/numan-backend/server/internal/service/security_service"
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
		numan_log.Warn(ctx).Err(errDel).Int64("comment_id", commentPayload.ID).Msg("Échec de la purge L1 du commentaire supprimé")
	}
	if errRem := object_cache_service.RemoveCommentFromZSET(ctx, commentPayload.PostID, commentPayload.ID); errRem != nil {
		numan_log.Warn(ctx).Err(errRem).Int64("post_id", commentPayload.PostID).Int64("comment_id", commentPayload.ID).Msg("Échec du retrait L1 du commentaire du ZSET")
	}

	// Décrémentation en Temps Réel du Post Parent
	if postPayload, errPost := object_cache_service.GetPostFromObjectCache(ctx, commentPayload.PostID); errPost == nil {
		postPayload.CommentCount -= 1
		if postPayload.CommentCount < 0 {
			postPayload.CommentCount = 0
		}

		if errPostCache := object_cache_service.SetPostInObjectCache(ctx, postPayload); errPostCache != nil {
			numan_log.Warn(ctx).Err(errPostCache).Int64("post_id", postPayload.ID).Msg("Échec de la mise à jour L1 du compteur de commentaires du post parent")
		}
		cache_service.UpdatePostRecommendationScore(ctx, postPayload)
	}

	// Application du statut de suppression logicielle
	commentPayload.Visibility = -1

	// ── ÉTAPE 3 : DÉLÉGATION AUX WORKERS BATCH (WRITE-BEHIND) ───────────────

	// L'ActionDelete va ordonner aux workers (most_cache, mongo, postgres)
	// de répercuter le -1 sur le CommentCount du post parent en BDD.
	errQueue := redis.EnqueueDB(ctx, commentPayload.ID, commentPayload.PostID, redis.EntityComment, redis.ActionDelete, commentPayload, redis.TargetAll)
	if errQueue != nil {
		numan_log.Error(ctx).Err(errQueue).Int64("comment_id", commentPayload.ID).Msg("Échec critique : Impossible d'enqueue la suppression du commentaire")
		// Error already wrapped by redis.EnqueueDB; propagate it without wrapping again.
		return errQueue
	}
	compliance_service.RecordLCENEvent(ctx, callerID, 0, compliance_models.LCENActionDelete, compliance_models.LCENEntityComment, commentPayload.ID)

	return nil
}
