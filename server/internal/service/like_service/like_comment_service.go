package like_service

import (
	"context"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/like_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/notification_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// ############################################################################
// # SERVICE : AIMER OU DÉSAIMER UN COMMENTAIRE (TOGGLE)
// ############################################################################

// ToggleCommentLike agit comme un routeur hybride : Tri synchrone en RAM + Persistance asynchrone.
func ToggleCommentLike(ctx context.Context, callerID int64, input like_models.LikeCommentInput) error {

	// ── ÉTAPE 0 : VALIDATION DU PAYLOAD D'ENTRÉE ────────────────────────────
	if err := input.Validate(); err != nil {
		// Error already wrapped by like_models.LikeCommentInput.Validate; propagate it without wrapping again.
		return err
	}
	if callerID <= 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'identifiant de l'utilisateur doit être strictement positif.", nil)
	}

	// ── ÉTAPE 1 : IDEMPOTENCE EN RAM (O(1)) ─────────────────────────────────
	// Bloque le Spam Clic instantanément pour protéger les Workers

	if input.Action == "like" {
		if !cache_service.TryAddLikeIdempotency(ctx, variables.LikeTargetTypeComment, input.CommentID, callerID) {
			return nil
		}
	} else {
		if !cache_service.TryRemoveLikeIdempotency(ctx, variables.LikeTargetTypeComment, input.CommentID, callerID) {
			return nil
		}
	}

	// ── ÉTAPE 2 : RÉCUPÉRATION DU COMMENTAIRE (CASCADE L1->L2->L3) ──────────

	commentPayload, errCascade := getCommentCascade(ctx, input.CommentID)
	if errCascade != nil {
		// Le commentaire est introuvable ou inaccessible, on annule l'idempotence et on rejette
		_ = cache_service.TryRemoveLikeIdempotency(ctx, variables.LikeTargetTypeComment, input.CommentID, callerID)
		// Error already wrapped by getCommentCascade; propagate it without wrapping again.
		return errCascade
	}
	if commentPayload.Visibility == variables.CommentVisibilitySoftDelete {
		_ = cache_service.TryRemoveLikeIdempotency(ctx, variables.LikeTargetTypeComment, input.CommentID, callerID)
		return numan_error.NewNotFound(numan_error.CodeNotFound, "Commentaire introuvable ou supprimé.", nil)
	}

	// ── ÉTAPE 3 : MISE À JOUR SYNCHRONE (ZSET + RAM L1) ─────────────────────

	deltaValue := 1.0
	redisActionType := redis.ActionCreate

	if input.Action == "unlike" {
		deltaValue = -1.0
		redisActionType = redis.ActionDelete
	}

	// Incrémentation immédiate de l'objet en L1
	commentPayload.LikeCount += int(deltaValue)
	if commentPayload.LikeCount < 0 {
		commentPayload.LikeCount = 0
	}
	commentPayload.Score += int(deltaValue)
	if errCache := object_cache_service.SetCommentInObjectCache(ctx, commentPayload); errCache != nil {
		numan_log.Warn(ctx).Err(errCache).Int64("comment_id", commentPayload.ID).Msg("Échec de la mise à jour L1 du compteur de likes du commentaire")
	}

	// Vérification opportuniste du Post Parent pour mettre à jour son classement (Tri à bulle)
	if object_cache_service.IsPostInObjectCache(ctx, commentPayload.PostID) {
		if errZSet := object_cache_service.IncrementCommentScoreInZSET(ctx, commentPayload.PostID, commentPayload.ID, deltaValue); errZSet != nil {
			numan_log.Warn(ctx).Err(errZSet).Int64("post_id", commentPayload.PostID).Int64("comment_id", commentPayload.ID).Msg("Échec de la mise à jour du score du commentaire dans le ZSET L1")
		}
	}

	// ── ÉTAPE 4 : DÉLÉGATION DE LA PERSISTANCE AUX WORKERS (WRITE-BEHIND) ───

	likeRecordPayload := like_models.LikePayload{
		ID:         pkg.GenerateID(),
		TargetType: variables.LikeTargetTypeComment,
		TargetID:   input.CommentID,
		UserID:     callerID,
		CreatedAt:  domain.NowTime().Format(time.RFC3339),
	}

	if err := likeRecordPayload.Validate(); err != nil {
		// Error already wrapped by like_models.LikePayload.Validate; propagate it without wrapping again.
		return err
	}

	errQueue := redis.EnqueueDB(ctx, likeRecordPayload.ID, commentPayload.PostID, redis.EntityLike, redisActionType, likeRecordPayload, redis.TargetAll)
	if errQueue != nil {
		numan_log.Error(ctx).Err(errQueue).Int64("comment_id", input.CommentID).Msg("Échec du Write-Behind pour ToggleCommentLike")
		return nil // On ne fait pas crasher l'UX pour une perte de like
	}

	// ── ÉTAPE 5 : NOTIFICATION TEMPS RÉEL ───────────────────────────────────

	if input.Action == "like" && commentPayload.UserID != callerID {
		go func() {
			errNotif := notification_service.DispatchNotification(context.Background(), commentPayload.UserID, callerID, variables.EventCommentLiked, commentPayload.ID)
			if errNotif != nil {
				numan_log.Error(ctx).Err(errNotif).Int64("comment_id", commentPayload.ID).Msg("Échec de l'envoi de la notification pour un like de commentaire")
			}
		}()
	}

	return nil
}
