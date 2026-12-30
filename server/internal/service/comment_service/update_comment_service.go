package comment_service

import (
	"context"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/comment_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/realtime_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/security_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// ############################################################################
// # SERVICE : MISE À JOUR DE COMMENTAIRE (ÉDITION)
// ############################################################################

// UpdateComment gère la modification en récupérant l'objet complet pour le Bulk Update des workers.
func UpdateComment(ctx context.Context, callerID int64, input comment_models.UpdateCommentInput) error {

	// ── ÉTAPE 0 : VALIDATION DU PAYLOAD D'ENTRÉE ────────────────────────────
	if err := input.Validate(); err != nil {
		// Error already wrapped by comment_models.UpdateCommentInput.Validate; propagate it without wrapping again.
		return err
	}

	// ── ÉTAPE 1 : VÉRIFICATION DES DROITS (SÉCURITÉ) ────────────────────────

	// LeftComment s'occupe de renvoyer CodeNotFound ou CodeForbidden proprement
	commentPayload, errSecurity := security_service.LeftComment(ctx, input.CommentID, callerID)
	if errSecurity != nil {
		// Error already wrapped by security_service.LeftComment; propagate it without wrapping again.
		return errSecurity
	}

	// ── ÉTAPE 2 : APPLICATION DES MODIFICATIONS ─────────────────────────────

	cleanContent := pkg.CleanStr(input.Content)
	if cleanContent == "" {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Le commentaire ne peut pas être vide.", nil)
	}

	commentPayload.Content = cleanContent
	commentPayload.UpdatedAt = domain.NowTime().Format(time.RFC3339)

	if err := commentPayload.Validate(); err != nil {
		// Error already wrapped by comment_models.CommentPayload.Validate; propagate it without wrapping again.
		return err
	}

	// ── ÉTAPE 3 : SAUVEGARDE ET DÉLÉGATION AUX WORKERS BATCH ────────────────

	// 1. Écrasement LFU immédiat en RAM
	if errCache := object_cache_service.SetCommentInObjectCache(ctx, commentPayload); errCache != nil {
		numan_log.Warn(ctx).Err(errCache).Dep(numan_log.DepRedis).CommentID(commentPayload.ID).Msg("comment_update_cache_set_failed")
	}

	// 2. Envoi de l'objet COMPLET dans la file asynchrone pour les workers (Mongo/Postgres)
	errQueue := redis.EnqueueDB(ctx, commentPayload.ID, 0, redis.EntityComment, redis.ActionUpdate, commentPayload, redis.TargetAll)
	if errQueue != nil {
		numan_log.Error(ctx).Err(errQueue).Dep(numan_log.DepRedis).CommentID(commentPayload.ID).Action(numan_log.ActionUpdate).Msg("comment_update_enqueue_failed")
		// Error already wrapped by redis.EnqueueDB; propagate it without wrapping again.
		return errQueue
	}

	if errWS := realtime_service.DistributeToUser(ctx, variables.NotificationCommentUpdated, commentPayload, callerID); errWS != nil {
		numan_log.Warn(ctx).Err(errWS).Dep(numan_log.DepWebSocket).CommentID(commentPayload.ID).Msg("comment_update_ws_distribute_failed")
	}

	return nil
}
