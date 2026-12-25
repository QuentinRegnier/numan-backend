package repost_service

import (
	"context"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/post_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/repost_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/post_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// GetUserReposts charge l'onglet Reposts d'un profil depuis user_reposts_index (L1 -> L2 -> L3)
// et applique le filtrage strict à la lecture (post supprimé, modéré, privé ou auteur bloqué ignorés silencieusement).
func GetUserReposts(ctx context.Context, callerID int64, input repost_models.GetUserRepostsInput) (repost_models.GetUserRepostsOutput, error) {
	if err := input.Validate(); err != nil {
		return repost_models.GetUserRepostsOutput{}, err
	}
	return getUserRepostsValidated(ctx, callerID, input)
}

// GetUserRepostsValidated exécute GetUserReposts en supposant input déjà validé par l'appelant.
func GetUserRepostsValidated(ctx context.Context, callerID int64, input repost_models.GetUserRepostsInput) (repost_models.GetUserRepostsOutput, error) {
	return getUserRepostsValidated(ctx, callerID, input)
}

func getUserRepostsValidated(ctx context.Context, callerID int64, input repost_models.GetUserRepostsInput) (repost_models.GetUserRepostsOutput, error) {
	if callerID <= 0 {
		return repost_models.GetUserRepostsOutput{}, numan_error.NewBadRequest(
			numan_error.CodeInvalidPayload,
			"L'identifiant de l'utilisateur doit être strictement positif.",
			nil,
		)
	}

	// Vérification de blocage bidirectionnel sur le profil cible (1 seul RTT L1 pipeline)
	if input.TargetUserID != callerID {
		targetToCaller, callerToTarget := cache_service.BilateralRelationValues(ctx, input.TargetUserID, callerID)
		if targetToCaller == variables.RelationStateBlocked || callerToTarget == variables.RelationStateBlocked {
			return repost_models.GetUserRepostsOutput{Items: []repost_models.ProfileRepostItem{}}, nil
		}
	}

	limit := input.Limit
	if limit <= 0 {
		limit = 20
	}

	// 1. Lecture de l'index dédié user_reposts_index (L1 -> L2 -> L3)
	entries, errIdx := cache_service.GetUserRepostsCascade(ctx, input.TargetUserID, input.Offset, limit, input.Force)
	if errIdx != nil {
		return repost_models.GetUserRepostsOutput{}, errIdx
	}
	if len(entries) == 0 {
		return repost_models.GetUserRepostsOutput{Items: []repost_models.ProfileRepostItem{}}, nil
	}

	// 2. Hydratation batch des publications originales
	postIDs := make([]int64, 0, len(entries))
	for _, e := range entries {
		if e.OriginalPostID > 0 {
			postIDs = append(postIDs, e.OriginalPostID)
		}
	}
	if len(postIDs) == 0 {
		return repost_models.GetUserRepostsOutput{Items: []repost_models.ProfileRepostItem{}}, nil
	}

	hydratedPosts, errPosts := post_service.GetPosts(ctx, callerID, post_models.GetPostInput{PostIDs: postIDs})
	if errPosts != nil {
		return repost_models.GetUserRepostsOutput{}, errPosts
	}

	byPostID := make(map[int64]post_models.GetPostOutput, len(hydratedPosts))
	for _, p := range hydratedPosts {
		byPostID[p.PostID] = p
	}

	// 3. Read-time filtering : ignorer silencieusement tout post supprimé, privé, modéré ou bloqué
	items := make([]repost_models.ProfileRepostItem, 0, len(entries))
	// Mémoïsation + batch HMGET pour vérifier tous les auteurs uniques en 1 seul RTT L1
	blockedAuthorCache := make(map[int64]bool, len(entries))
	if input.TargetUserID != callerID {
		// Déjà vérifié comme non bloqué lors du contrôle profil cible ci-dessus
		blockedAuthorCache[input.TargetUserID] = false
	}

	var uncachedAuthors []int64
	for _, e := range entries {
		postView, exists := byPostID[e.OriginalPostID]
		if !exists || postView.Error != "" || postView.Data.ID <= 0 || postView.Data.Visibility != variables.PostVisibilityAll {
			continue
		}
		authorID := postView.Data.UserID
		if authorID == callerID {
			continue
		}
		if _, already := blockedAuthorCache[authorID]; !already {
			blockedAuthorCache[authorID] = false
			uncachedAuthors = append(uncachedAuthors, authorID)
		}
	}
	if len(uncachedAuthors) > 0 {
		states := cache_service.RelationValuesFromCallerBatch(ctx, callerID, uncachedAuthors)
		for i, authorID := range uncachedAuthors {
			if states[i] == variables.RelationStateBlocked {
				blockedAuthorCache[authorID] = true
			}
		}
	}

	for _, e := range entries {
		postView, exists := byPostID[e.OriginalPostID]
		if !exists || postView.Error != "" || postView.Data.ID <= 0 {
			continue
		}
		// Un repost ne peut jamais exposer une publication devenue privée, supprimée, modérée ou en quarantaine
		if postView.Data.Visibility != variables.PostVisibilityAll {
			continue
		}
		// Double contrôle blocage lecteur -> auteur original (post_service vérifie auteur -> lecteur)
		if authorID := postView.Data.UserID; authorID != callerID && blockedAuthorCache[authorID] {
			continue
		}
		items = append(items, repost_models.ProfileRepostItem{
			RepostID:       e.RepostID,
			OriginalPostID: e.OriginalPostID,
			RepostedAt:     e.CreatedAt,
			Post:           postView,
		})
	}

	return repost_models.GetUserRepostsOutput{Items: items}, nil
}
