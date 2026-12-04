package post_service

import (
	"context"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/compliance_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/post_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/algorithm_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/compliance_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/security_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// ############################################################################
// # SERVICE : RÉTRACTATION D'UNE PUBLICATION (SOFT DELETE)
// ############################################################################

func DeletePost(ctx context.Context, callerID int64, input post_models.DeletePostInput) error {
	if err := input.Validate(); err != nil {
		// Error already wrapped by post_models.DeletePostInput.Validate; propagate it without wrapping again.
		return err
	}

	// ── ÉTAPE 1 : CONTRÔLE D'ACCÈS ZERO-TRUST ET RÉCUPÉRATION DU POST ───────
	postPayload, errSecurity := security_service.LeftPost(ctx, input.PostID, callerID)
	if errSecurity != nil {
		// Error already wrapped by security_service.LeftPost; propagate it without wrapping again.
		return errSecurity
	}

	// ── ÉTAPE 2 : MUTATION SYNCHRONE DES CACHES (BOUCLIER TOMBSTONE L1) ─────

	// A. Tombstone Pattern : On garde le post en RAM mais on le marque supprimé
	// Cela protège Mongo/Postgres des requêtes fantômes (Cache Hit positif sur un objet mort).
	postPayload.Visibility = variables.PostVisibilityDeleted // (ex: -1)
	postPayload.UpdatedAt = domain.NowMillis()
	if errCache := object_cache_service.SetPostInObjectCache(ctx, postPayload); errCache != nil {
		numan_log.Warn(ctx).Err(errCache).Int64("post_id", input.PostID).Msg("Échec de la mise à jour Tombstone L1 du post supprimé")
	}

	// B. Purge de la Timeline Utilisateur (Le post disparaît du profil)
	if errProfile := cache_service.RemovePostFromUserProfile(ctx, postPayload.UserID, input.PostID); errProfile != nil {
		numan_log.Warn(ctx).Err(errProfile).Int64("post_id", input.PostID).Int64("user_id", postPayload.UserID).Msg("Échec de la purge du post dans la timeline utilisateur L1")
	}

	// C. Purge des Commentaires en RAM associés à ce post (ZSET + JSON L1)
	object_cache_service.PurgePostCommentsFromL1(ctx, input.PostID)

	// D. Suppression Algorithmique (LSH) et Éviction immédiate du Magasin public (MOST Cache)
	if errVec := algorithm_service.PurgePostVectors(ctx, input.PostID); errVec != nil {
		numan_log.Warn(ctx).Err(errVec).Int64("post_id", input.PostID).Msg("Échec de la purge des vecteurs LSH du post supprimé")
	}
	cache_service.EvictPostFromPublicTrends(ctx, postPayload)

	// E. Purge absolue des Médias associés en RAM (Eux ne sont pas requis en Tombstone)
	for _, mediaID := range postPayload.MediaIDs {
		if errMedia := object_cache_service.DeleteMediaFromObjectCache(ctx, mediaID); errMedia != nil {
			numan_log.Warn(ctx).Err(errMedia).Int64("post_id", input.PostID).Int64("media_id", mediaID).Msg("Échec de la purge L1 d'un média associé au post supprimé")
		}
	}

	// ── ÉTAPE 3 : DÉLÉGATION DE LA PERSISTANCE (CASCADE BDD WRITE-BEHIND) ───
	errQueue := redis.EnqueueDB(ctx, postPayload.ID, 0, redis.EntityPost, redis.ActionDelete, postPayload, redis.TargetAll)
	if errQueue != nil {
		numan_log.Error(ctx).Err(errQueue).Int64("post_id", input.PostID).Msg("Échec du Write-Behind lors de la suppression d'un post")
		// Error already wrapped by redis.EnqueueDB; propagate it without wrapping again.
		return errQueue
	}
	compliance_service.RecordLCENEvent(ctx, callerID, 0, compliance_models.LCENActionDelete, compliance_models.LCENEntityPost, postPayload.ID)

	return nil
}
