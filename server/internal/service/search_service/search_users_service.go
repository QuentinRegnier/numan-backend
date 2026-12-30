package search_service

import (
	"context"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/auth_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/search_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/media_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// ############################################################################
// # SERVICE : RECHERCHE D'UTILISATEURS (COMPTES)
// ############################################################################

// searchUsers orchestre la recherche ultrarapide via le Speed Cache Redis (ZSET Lex)
// et déclenche l'hydratation en lot des avatars à la volée.
func searchUsers(ctx context.Context, callerID int64, input search_models.UserSearchInput) (search_models.UserSearchOutput, error) {
	if err := input.Validate(); err != nil {
		// Error already wrapped by search_models.UserSearchInput.Validate; propagate it without wrapping again.
		return search_models.UserSearchOutput{}, err
	}
	if input.Limit == 0 {
		input.Limit = variables.DefaultGlobalSearchLimit
		if input.Limit <= 0 {
			input.Limit = 20
		}
	}

	// ── ÉTAPE 1 : RECHERCHE L1 EN RAM (O(log N)) ────────────────────────────

	// Aucun fallback BDD n'est prévu ici pour garantir un temps de réponse < 5ms
	// indispensable pour l'autocomplétion pendant la frappe utilisateur.

	liteUsersResults, errRedis := cache_service.SearchUserByPrefix(ctx, input.Prefix, input.Offset, input.Limit)
	if errRedis != nil {
		// Error already wrapped by cache_service.SearchUserByPrefix; propagate it without wrapping again.
		return search_models.UserSearchOutput{}, errRedis
	}

	// Coupe-circuit sécurisé (Protection contre le retour null)
	if len(liteUsersResults) == 0 {
		return search_models.UserSearchOutput{
			Users: make([]auth_models.UserLiteView, 0),
		}, nil
	}

	// ── ÉTAPE 2 : HYDRATATION EN LOT VIA PRÉSENCE ET DOMAINE MÉDIA ──────────

	userIDs := make([]int64, len(liteUsersResults))
	for i, userLite := range liteUsersResults {
		userIDs[i] = userLite.ID
	}
	onlineFlags := cache_service.AreUsersOnlineSlice(ctx, userIDs)

	hydratedUserViews := make([]auth_models.UserLiteView, len(liteUsersResults))
	avatarCount := 0
	for i, userLite := range liteUsersResults {
		hydratedUserViews[i] = auth_models.UserLiteView{
			User:     userLite,
			IsOnline: onlineFlags[i],
		}
		if userLite.ProfilePictureID > 0 {
			avatarCount++
		}
	}

	if avatarCount == 1 {
		for i, userLite := range liteUsersResults {
			if userLite.ProfilePictureID > 0 {
				if mediaView, errMedia := media_service.GenerateMediaViewCascade(ctx, userLite.ProfilePictureID, userLite.ID, 0, callerID); errMedia == nil {
					hydratedUserViews[i].Avatar = mediaView
				}
				break
			}
		}
	} else if avatarCount > 1 {
		avatarReqs := make([]media_service.AvatarMediaRequest, 0, avatarCount)
		for _, userLite := range liteUsersResults {
			if userLite.ProfilePictureID > 0 {
				avatarReqs = append(avatarReqs, media_service.AvatarMediaRequest{
					MediaID:  userLite.ProfilePictureID,
					AuthorID: userLite.ID,
				})
			}
		}
		avatarViews, avatarErrs := media_service.GenerateAvatarViewsBatch(ctx, avatarReqs, callerID)
		pos := 0
		for i, userLite := range liteUsersResults {
			if userLite.ProfilePictureID > 0 {
				if pos < len(avatarErrs) && avatarErrs[pos] == nil {
					hydratedUserViews[i].Avatar = avatarViews[pos]
				}
				pos++
			}
		}
	}

	return search_models.UserSearchOutput{
		Users: hydratedUserViews,
	}, nil
}
