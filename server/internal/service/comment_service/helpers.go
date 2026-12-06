package comment_service

import (
	"context"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/comment_models"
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

// hydrateCommentOutput assemble l'output final du commentaire en récupérant le pseudo
// et l'avatar sécurisé (HMAC) de son auteur via le Speed Cache.
func hydrateCommentOutput(ctx context.Context, callerID int64, commentPayload comment_models.CommentPayload) comment_models.GetCommentOutput {
	var avatarView media_models.MediaView // Zéro-valeur par défaut (pas de pointeur)
	var authorUsername string

	// Lecture ultra-rapide O(1) de l'empreinte de l'auteur dans le Speed Cache
	if authorLite, errLite := cache_service.GetUserLite(ctx, commentPayload.UserID); errLite == nil {

		authorUsername = authorLite.Username

		if authorLite.ProfilePictureID > 0 {
			// Appel du domaine Média pour signer cryptographiquement l'URL (S3/MinIO)
			// targetID = 0 (pas de post spécifique lié à la photo de profil)
			if view, errMedia := media_service.GenerateMediaViewCascade(ctx, authorLite.ProfilePictureID, authorLite.ID, 0, callerID); errMedia == nil {
				avatarView = view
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

// fetchCommentsCascade gère l'hydratation L1 -> L2 -> L3 pour un lot (batch) d'IDs.
// Il garantit que chaque commentaire manquant en RAM remonte depuis les disques froids.
func fetchCommentsCascade(ctx context.Context, commentIDs []int64) map[int64]comment_models.CommentPayload {
	commentsMap := make(map[int64]comment_models.CommentPayload)
	var missingFromL1 []int64

	// ── ÉTAPE 1 : OBJECT CACHE LFU (REDIS) ──────────────────────────────────

	for _, id := range commentIDs {
		if commentPayload, errL1 := object_cache_service.GetCommentFromObjectCache(ctx, id); errL1 == nil {
			commentsMap[id] = commentPayload
		} else {
			missingFromL1 = append(missingFromL1, id)
		}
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
			if errSet := object_cache_service.SetCommentInObjectCache(ctx, commentPayload); errSet != nil {
				numan_log.Warn(ctx).Err(errSet).Dep(numan_log.DepRedis).CommentID(commentPayload.ID).Action(numan_log.ActionHydrate).Msg("comment_l1_heal_from_l2_failed")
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

	// ── ÉTAPE 3 : COLD STORAGE (POSTGRESQL) ─────────────────────────────────

	for _, id := range missingFromL2 {
		if commentPayload, errPg := postgres.FuncGetComment(ctx, id); errPg == nil {
			commentsMap[commentPayload.ID] = commentPayload

			// AUTO-GUÉRISON L3 -> L2 & L1
			go func(c comment_models.CommentPayload) {
				bgCtx := numan_log.DetachContext(ctx)
				// L1 : Hydratation immédiate en RAM
				if errSet := object_cache_service.SetCommentInObjectCache(bgCtx, c); errSet != nil {
					numan_log.Warn(bgCtx).Err(errSet).Dep(numan_log.DepRedis).CommentID(c.ID).Action(numan_log.ActionHydrate).Msg("comment_l1_heal_from_l3_failed")
				}

				// L2 : Réplication asynchrone vers Mongo
				if errQueue := redis.EnqueueDB(bgCtx, c.ID, c.PostID, redis.EntityComment, redis.ActionUpdate, c, redis.TargetMongo); errQueue != nil {
					numan_log.Warn(bgCtx).Err(errQueue).Dep(numan_log.DepRedis).CommentID(c.ID).Action(numan_log.ActionHydrate).Msg("comment_l2_heal_enqueue_failed")
				}
			}(commentPayload)
		} else {
			numan_log.Error(ctx).Err(errPg).Dep(numan_log.DepPostgres).CommentID(id).Msg("comment_l3_fetch_failed")
		}
	}

	return commentsMap
}
