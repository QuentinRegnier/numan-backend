package search_service

import (
	"context"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/conversation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/search_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/media_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// ############################################################################
// # SERVICE : RECHERCHE DE COMMUNAUTÉS
// ############################################################################

// searchCommunities orchestre la recherche ultrarapide de communautés publiques
// via le Speed Cache (O(log(N))) et génère en lot les URL signées pour les avatars.
func searchCommunities(ctx context.Context, callerID int64, input search_models.CommunitySearchInput) (search_models.CommunitySearchOutput, error) {
	if err := input.Validate(); err != nil {
		// Error already wrapped by search_models.CommunitySearchInput.Validate; propagate it without wrapping again.
		return search_models.CommunitySearchOutput{}, err
	}
	if input.Limit == 0 {
		input.Limit = variables.DefaultGlobalSearchLimit
		if input.Limit <= 0 {
			input.Limit = 20
		}
	}

	// ── ÉTAPE 1 : RÉSOLUTION DE L'INDEX DANS LE SPEED CACHE (L1) ────────────
	liteCommunitiesResults, errRedis := cache_service.SearchCommunitiesByPrefix(ctx, input.Prefix, input.Offset, input.Limit)
	if errRedis != nil {
		// Error already wrapped by cache_service.SearchCommunitiesByPrefix; propagate it without wrapping again.
		return search_models.CommunitySearchOutput{}, errRedis
	}

	if len(liteCommunitiesResults) == 0 {
		return search_models.CommunitySearchOutput{
			Communities: make([]conversation_models.CommunityLiteView, 0),
		}, nil
	}

	// ── ÉTAPE 2 : HYDRATATION EN LOT VIA LE DOMAINE MÉDIA ───────────────────

	hydratedCommunityViews := make([]conversation_models.CommunityLiteView, len(liteCommunitiesResults))
	avatarCount := 0
	for i, communityLite := range liteCommunitiesResults {
		hydratedCommunityViews[i] = conversation_models.CommunityLiteView{
			ID:          communityLite.ID,
			Name:        communityLite.Name,
			Description: communityLite.Description,
			MemberCount: communityLite.MemberCount,
		}
		if communityLite.ProfilePictureID > 0 {
			avatarCount++
		}
	}

	if avatarCount == 1 {
		for i, communityLite := range liteCommunitiesResults {
			if communityLite.ProfilePictureID > 0 {
				if mediaView, errMedia := media_service.GenerateMediaViewCascade(ctx, communityLite.ProfilePictureID, communityLite.ID, 0, callerID); errMedia == nil {
					hydratedCommunityViews[i].Avatar = mediaView
				}
				break
			}
		}
	} else if avatarCount > 1 {
		avatarReqs := make([]media_service.AvatarMediaRequest, 0, avatarCount)
		for _, communityLite := range liteCommunitiesResults {
			if communityLite.ProfilePictureID > 0 {
				avatarReqs = append(avatarReqs, media_service.AvatarMediaRequest{
					MediaID:  communityLite.ProfilePictureID,
					AuthorID: communityLite.ID,
				})
			}
		}
		avatarViews, avatarErrs := media_service.GenerateAvatarViewsBatch(ctx, avatarReqs, callerID)
		pos := 0
		for i, communityLite := range liteCommunitiesResults {
			if communityLite.ProfilePictureID > 0 {
				if pos < len(avatarErrs) && avatarErrs[pos] == nil {
					hydratedCommunityViews[i].Avatar = avatarViews[pos]
				}
				pos++
			}
		}
	}

	return search_models.CommunitySearchOutput{
		Communities: hydratedCommunityViews,
	}, nil
}
