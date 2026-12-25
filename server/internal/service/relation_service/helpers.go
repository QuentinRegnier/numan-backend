package relation_service

import (
	"context"
	"sync"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/auth_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/media_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/relation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/media_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// ############################################################################
// # UTILITAIRES : RÉCUPÉRATION ET HYDRATATION DES RELATIONS
// ############################################################################

// fetchRelationsHydrated est le moteur central du domaine relationnel.
// Il gère la pagination via le Speed Cache L1, le fallback vers PostgreSQL,
// l'application des règles de confidentialité et l'hydratation massive (O(1)) des profils.
func fetchRelationsHydrated(ctx context.Context, callerID int64, primaryTargetID int64, targetState int, searchDirection string, fetchLimit int64, fetchOffset int64) ([]relation_models.RelationUserView, error) {

	// ── ÉTAPE 1 : CONTRÔLE DE CONFIDENTIALITÉ (ZERO-TRUST) ──────────────────

	primaryUserLite, errCache := cache_service.GetUserLite(ctx, primaryTargetID)
	if errCache != nil {
		return []relation_models.RelationUserView{}, numan_error.NewNotFound(numan_error.CodeNotFound, "Nous ne trouvons pas ce profil.", nil)
	}

	// L'utilisateur peut toujours voir ses propres relations
	if callerID != primaryTargetID {
		relationStateWithTarget := cache_service.RelationValue(ctx, primaryTargetID, callerID)

		canViewConnections := false

		switch primaryUserLite.HideConnections {
		case variables.ConnectionsVisibilityPublic:
			canViewConnections = true
		case variables.ConnectionsVisibilityFollowers:
			canViewConnections = relationStateWithTarget >= variables.RelationStateFollow
		case variables.ConnectionsVisibilityFriends:
			canViewConnections = relationStateWithTarget == variables.RelationStateFriend
		case variables.ConnectionsVisibilityPrivate:
			canViewConnections = false
		}

		// Règle de blocage absolue
		if relationStateWithTarget == variables.RelationStateBlocked {
			canViewConnections = false
		}

		if !canViewConnections {
			return []relation_models.RelationUserView{}, numan_error.NewForbidden(numan_error.CodeForbidden, "Vous n'avez pas la permission de consulter cette liste.", nil)
		}
	}

	// ── ÉTAPE 2 : RÉSOLUTION DE L'INDEX (L1 -> L3 BYPASS MONGO) ─────────────

	// TENTATIVE L1 (ZSET RAM Parfaitement Temporel & Continu)
	matchedUserIDs, errCacheIndex := cache_service.GetRelationsByDirectionPaginatedFromCache(ctx, primaryTargetID, targetState, searchDirection, fetchLimit, fetchOffset)

	// FALLBACK L3 (PostgreSQL - Bypass total de Mongo L2 en raison du "Hole problem")
	if errCacheIndex != nil || len(matchedUserIDs) == 0 {
		matchedUserIDsFromPg, errPg := postgres.FuncLoadRelationsByDirectionPaginated(ctx, primaryTargetID, targetState, searchDirection, fetchLimit, fetchOffset)
		if errPg != nil {
			// Error already wrapped by postgres.FuncLoadRelationsByDirectionPaginated; propagate it without wrapping again.
			return nil, errPg
		}
		matchedUserIDs = matchedUserIDsFromPg
	}

	// ── ÉTAPE 3 : HYDRATATION EN MASSE VIA SPEED CACHE (L1 -> L2 -> L3) ─────
	if len(matchedUserIDs) == 0 {
		return make([]relation_models.RelationUserView, 0), nil
	}

	// Vague parallèle 1 : profils allégés + états relationnels + présence en ligne (1 RTT mur)
	var (
		usersLiteSlice       []lite_models.UserLiteRequest
		usersOK              []bool
		viewerRelationStates []int
		onlineStates         []bool
		wgHydrate            sync.WaitGroup
	)
	wgHydrate.Add(3)
	go func() {
		defer wgHydrate.Done()
		usersLiteSlice, usersOK = cache_service.GetUsersLiteSlice(ctx, matchedUserIDs)
	}()
	go func() {
		defer wgHydrate.Done()
		viewerRelationStates = cache_service.RelationValuesBatch(ctx, matchedUserIDs, callerID)
	}()
	go func() {
		defer wgHydrate.Done()
		onlineStates = cache_service.AreUsersOnlineSlice(ctx, matchedUserIDs)
	}()
	wgHydrate.Wait()

	// Vague 2 : résolution batchée des avatars (1 MGET L1 -> 1 Mongo $in -> 1 PG ANY)
	avatarReqs := make([]media_service.AvatarMediaRequest, 0, len(matchedUserIDs))
	avatarSlotByIdx := make([]int, len(matchedUserIDs))
	for i, matchedID := range matchedUserIDs {
		avatarSlotByIdx[i] = -1
		if usersOK[i] && usersLiteSlice[i].ProfilePictureID > 0 {
			avatarSlotByIdx[i] = len(avatarReqs)
			avatarReqs = append(avatarReqs, media_service.AvatarMediaRequest{
				MediaID:  usersLiteSlice[i].ProfilePictureID,
				AuthorID: matchedID,
			})
		}
	}

	var avatarViews []media_models.MediaView
	var avatarErrs []error
	if len(avatarReqs) > 0 {
		avatarViews, avatarErrs = media_service.GenerateAvatarViewsBatch(ctx, avatarReqs, callerID)
	}

	hydratedUserViews := make([]relation_models.RelationUserView, 0, len(matchedUserIDs))
	for i := range matchedUserIDs {
		if !usersOK[i] {
			continue
		}

		var userAvatarView media_models.MediaView
		if slot := avatarSlotByIdx[i]; slot >= 0 && slot < len(avatarErrs) && avatarErrs[slot] == nil {
			userAvatarView = avatarViews[slot]
		}

		hydratedUserViews = append(hydratedUserViews, relation_models.RelationUserView{
			UserLiteView: auth_models.UserLiteView{
				User:     usersLiteSlice[i],
				Avatar:   userAvatarView,
				IsOnline: onlineStates[i],
			},
			ViewerRelationState: viewerRelationStates[i],
		})
	}

	return hydratedUserViews, nil
}
