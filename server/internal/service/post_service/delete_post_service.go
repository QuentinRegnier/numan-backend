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
	"github.com/QuentinRegnier/numan-backend/server/internal/service/realtime_service"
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
	wasPublic := postPayload.Visibility == variables.PostVisibilityAll
	postPayload.Visibility = variables.PostVisibilityDeleted // (ex: -1)
	postPayload.UpdatedAt = domain.NowMillis()
	if errCache := object_cache_service.SetPostInObjectCache(ctx, postPayload); errCache != nil {
		numan_log.Warn(ctx).Err(errCache).Dep(numan_log.DepRedis).PostID(input.PostID).Msg("post_delete_tombstone_cache_failed")
	}

	// B. Purge de la Timeline Utilisateur (Le post disparaît du profil)
	if errProfile := cache_service.RemovePostFromUserProfile(ctx, postPayload.UserID, input.PostID); errProfile != nil {
		numan_log.Warn(ctx).Err(errProfile).Dep(numan_log.DepRedis).PostID(input.PostID).TargetUserID(postPayload.UserID).Msg("post_delete_timeline_purge_failed")
	}

	// C. Purge des Commentaires en RAM associés à ce post (ZSET + JSON L1)
	object_cache_service.PurgePostCommentsFromL1(ctx, input.PostID)

	// D. Suppression Algorithmique (LSH) et Éviction immédiate du Magasin public (MOST Cache)
	if errVec := algorithm_service.PurgePostVectors(ctx, input.PostID); errVec != nil {
		numan_log.Warn(ctx).Err(errVec).Dep(numan_log.DepRedis).PostID(input.PostID).Msg("post_delete_lsh_vectors_purge_failed")
	}
	if wasPublic {
		cache_service.EvictPostFromPublicTrends(ctx, postPayload)
		cache_service.PurgeVIPRepostTagsForPost(ctx, postPayload)
	}

	// E. Purge absolue des Médias associés en RAM (Eux ne sont pas requis en Tombstone)
	for _, mediaID := range postPayload.MediaIDs {
		if errMedia := object_cache_service.DeleteMediaFromObjectCache(ctx, mediaID); errMedia != nil {
			numan_log.Warn(ctx).Err(errMedia).Dep(numan_log.DepRedis).PostID(input.PostID).MediaID(mediaID).Msg("post_delete_media_cache_purge_failed")
		}
	}

	// ── ÉTAPE 3 : DÉLÉGATION DE LA PERSISTANCE (CASCADE BDD WRITE-BEHIND) ───
	if errQueue := enqueuePostWithLCEN(ctx, callerID, postPayload.ID, redis.ActionDelete, compliance_models.LCENActionDelete, postPayload); errQueue != nil {
		numan_log.Error(ctx).Err(errQueue).Dep(numan_log.DepRedis).PostID(input.PostID).Action(numan_log.ActionDelete).Msg("post_delete_enqueue_failed")
		// Error already wrapped by redis.EnqueueDBBatch; propagate it without wrapping again.
		return errQueue
	}

	wsTargets := []int64{callerID}
	if postPayload.UserID > 0 && postPayload.UserID != callerID {
		wsTargets = append(wsTargets, postPayload.UserID)
	}
	wsPayload := map[string]any{
		"post_id":    postPayload.ID,
		"user_id":    postPayload.UserID,
		"updated_at": postPayload.UpdatedAt,
	}
	if errWS := realtime_service.DistributeToUsers(ctx, variables.NotificationPostDeleted, wsPayload, wsTargets); errWS != nil {
		numan_log.Warn(ctx).Err(errWS).Dep(numan_log.DepWebSocket).PostID(postPayload.ID).Msg("post_delete_ws_distribute_failed")
	}

	return nil
}
