package saved_service

import (
	"context"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/post_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/saved_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/mongo"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/post_service"
)

// ############################################################################
// # SERVICE : RÉCUPÉRATION DES PUBLICATIONS SAUVEGARDÉES
// ############################################################################

// GetSavedPosts récupère la liste paginée des favoris d'un utilisateur
// avec la garantie d'auto-guérison en cascade L1 -> L2 -> L3.
func GetSavedPosts(ctx context.Context, callerID int64, input saved_models.GetSavedInput) ([]post_models.GetPostOutput, error) {
	if callerID <= 0 {
		return nil, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'identifiant de l'utilisateur doit être strictement positif.", nil)
	}
	if err := input.Validate(); err != nil {
		// Error already wrapped by saved_models.GetSavedInput.Validate; propagate it without wrapping again.
		return nil, err
	}
	if input.Limit == 0 {
		input.Limit = 50
	}
	var targetPostIDs []int64

	// ── ÉTAPE 1 : TENTATIVE L1 (RAM REDIS ZSET) ─────────────────────────────

	cachedPostIDs, errCache := object_cache_service.GetSavedPostIDs(ctx, callerID, input.Offset, input.Limit)
	if errCache == nil && len(cachedPostIDs) > 0 {
		targetPostIDs = cachedPostIDs
	} else {

		// ── ÉTAPE 2 : FALLBACK L2 (MONGODB WARM STORAGE) ────────────────────
		savedPayloadsFromMongo, errMongo := mongo.MongoLoadSavedPosts(ctx, callerID, input.Limit, input.Offset)

		if errMongo == nil && len(savedPayloadsFromMongo) > 0 {
			for _, savedPayload := range savedPayloadsFromMongo {
				targetPostIDs = append(targetPostIDs, savedPayload.PostID)

				// AUTO-GUÉRISON L1 (ZSET)
				if errRehydrate := object_cache_service.AddSavedToZSET(ctx, callerID, savedPayload.PostID, float64(savedPayload.CreatedAt)); errRehydrate != nil {
					numan_log.Warn(ctx).Err(errRehydrate).Int64("user_id", callerID).Int64("post_id", savedPayload.PostID).Msg("Échec de l'auto-guérison L1 (ZSET favoris) depuis L2")
				}
			}
		} else {

			// ── ÉTAPE 3 : FALLBACK ABSOLU L3 (POSTGRESQL COLD STORAGE) ──────
			savedPayloadsFromPostgres, errPg := postgres.FuncLoadSavedPostsKeyset(ctx, callerID, input.BeforeCreatedAt, input.BeforeID, input.Limit)
			if errPg != nil {
				numan_log.Error(ctx).Err(errPg).Int64("user_id", callerID).Msg("Erreur L3 lors de la récupération des posts sauvegardés")
				// Error already wrapped by postgres.FuncLoadSavedPostsKeyset; propagate it without wrapping again.
				return nil, errPg
			}

			if len(savedPayloadsFromPostgres) > 0 {
				for _, savedPayload := range savedPayloadsFromPostgres {
					targetPostIDs = append(targetPostIDs, savedPayload.PostID)

					// AUTO-GUÉRISON L1 (Synchrone en RAM)
					if errRehydrate := object_cache_service.AddSavedToZSET(ctx, callerID, savedPayload.PostID, float64(savedPayload.CreatedAt)); errRehydrate != nil {
						numan_log.Warn(ctx).Err(errRehydrate).Int64("user_id", callerID).Int64("post_id", savedPayload.PostID).Msg("Échec de l'auto-guérison L1 (ZSET favoris) depuis L3")
					}

					// AUTO-GUÉRISON L2 (Asynchrone via Workers)
					go func(payload saved_models.SavedPayload) {
						backgroundCtx := context.Background()
						// PartitionKey = UserID pour centraliser les favoris d'un même utilisateur
						if errQueue := redis.EnqueueDB(backgroundCtx, payload.ID, payload.UserID, redis.EntitySaved, redis.ActionUpdate, payload, redis.TargetMongo); errQueue != nil {
							numan_log.Warn(backgroundCtx).Err(errQueue).Int64("user_id", payload.UserID).Int64("post_id", payload.PostID).Msg("Échec de l'auto-guérison L2 (MongoDB favoris) depuis L3")
						}
					}(savedPayload)
				}
			}
		}
	}

	// ── ÉTAPE 4 : COUPE-CIRCUIT (AUCUN FAVORI) ──────────────────────────────

	if len(targetPostIDs) == 0 {
		return []post_models.GetPostOutput{}, nil
	}

	// ── ÉTAPE 5 : DÉLÉGATION AU POST_SERVICE POUR HYDRATATION MASSIVE ───────

	// On passe la liste d'IDs au pipeline unifié GetPosts qui va s'occuper :
	// - De vérifier les droits d'accès
	// - De filtrer les posts supprimés ou restreints (abonnés/amis)
	// - De générer les URLs S3/MinIO signées (HMAC)
	// - D'hydrater les commentaires
	requestInput := post_models.GetPostInput{
		PostIDs: targetPostIDs,
	}

	hydratedPostsResults, err := post_service.GetPosts(ctx, callerID, requestInput)
	if err != nil {
		numan_log.Error(ctx).Err(err).Int64("user_id", callerID).Msg("Erreur lors de l'hydratation des posts sauvegardés")
		// Error already wrapped by post_service.GetPosts; propagate it without wrapping again.
		return nil, err
	}

	return hydratedPostsResults, nil
}
