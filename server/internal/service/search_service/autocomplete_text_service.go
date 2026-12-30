package search_service

import (
	"context"
	"net/http"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/auth_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/conversation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/search_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/media_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// ############################################################################
// # SERVICE : AUTOCOMPLÉTION GLOBALE (UTILISATEURS & COMMUNAUTÉS)
// ############################################################################

func AutocompleteText(ctx context.Context, callerID int64, input search_models.AutocompleteTextInput) (search_models.AutocompleteTextOutput, error) {
	if err := input.Validate(); err != nil {
		// Error already wrapped by search_models.AutocompleteTextInput.Validate; propagate it without wrapping again.
		return search_models.AutocompleteTextOutput{}, err
	}
	if input.Limit == 0 {
		input.Limit = variables.DefaultGlobalSearchLimit
		if input.Limit <= 0 {
			input.Limit = 10
		}
	}

	// ── ÉTAPE 1 : RECHERCHE UNIFIÉE L1 (UTILISATEURS + PRÉSENCE + COMMUNAUTÉS) ─
	l1Data := cache_service.AutocompleteTextL1(ctx, input.Query, input.Offset, input.Limit)

	if l1Data.UsersErr != nil {
		if appErr, ok := numan_error.AsAppError(l1Data.UsersErr); ok && appErr.HTTPStatus < http.StatusInternalServerError {
			// Error already wrapped by cache_service.AutocompleteTextL1; propagate it without wrapping again.
			return search_models.AutocompleteTextOutput{}, l1Data.UsersErr
		}
		numan_log.Warn(ctx).Err(l1Data.UsersErr).Msg("autocomplete_users_partial_failed")
	}

	if l1Data.CommErr != nil {
		if appErr, ok := numan_error.AsAppError(l1Data.CommErr); ok && appErr.HTTPStatus < http.StatusInternalServerError {
			// Error already wrapped by cache_service.AutocompleteTextL1; propagate it without wrapping again.
			return search_models.AutocompleteTextOutput{}, l1Data.CommErr
		}
		numan_log.Warn(ctx).Err(l1Data.CommErr).Msg("autocomplete_communities_partial_failed")
	}

	if l1Data.UsersErr != nil && l1Data.CommErr != nil {
		// Error already wrapped by cache_service.AutocompleteTextL1; propagate it without wrapping again.
		return search_models.AutocompleteTextOutput{}, l1Data.UsersErr
	}

	// ── ÉTAPE 2 : ASSEMBLAGE DES VUES + COMPTAGE DES AVATARS ────────────────
	var (
		userViews     []auth_models.UserLiteView
		commViews     []conversation_models.CommunityLiteView
		totalAvatars  int
		singleIsComm  bool
		singleIdx     int
		singleMediaID int64
		singleOwnerID int64
	)

	if l1Data.UsersErr == nil && len(l1Data.Users) > 0 {
		userViews = make([]auth_models.UserLiteView, len(l1Data.Users))
		for i, u := range l1Data.Users {
			online := i < len(l1Data.UserOnline) && l1Data.UserOnline[i]
			userViews[i] = auth_models.UserLiteView{
				User:     u,
				IsOnline: online,
			}
			if u.ProfilePictureID > 0 {
				totalAvatars++
				singleIsComm = false
				singleIdx = i
				singleMediaID = u.ProfilePictureID
				singleOwnerID = u.ID
			}
		}
	} else {
		userViews = make([]auth_models.UserLiteView, 0)
	}

	if l1Data.CommErr == nil && len(l1Data.Communities) > 0 {
		commViews = make([]conversation_models.CommunityLiteView, len(l1Data.Communities))
		for i, c := range l1Data.Communities {
			commViews[i] = conversation_models.CommunityLiteView{
				ID:          c.ID,
				Name:        c.Name,
				Description: c.Description,
				MemberCount: c.MemberCount,
			}
			if c.ProfilePictureID > 0 {
				totalAvatars++
				singleIsComm = true
				singleIdx = i
				singleMediaID = c.ProfilePictureID
				singleOwnerID = c.ID
			}
		}
	} else {
		commViews = make([]conversation_models.CommunityLiteView, 0)
	}

	// ── ÉTAPE 3 : HYDRATATION MÉDIA EN LOT UNIQUE (UTILISATEURS + COMMUNAUTÉS) ─
	if totalAvatars == 1 {
		if mediaView, errMedia := media_service.GenerateMediaViewCascade(ctx, singleMediaID, singleOwnerID, 0, callerID); errMedia == nil {
			if singleIsComm {
				commViews[singleIdx].Avatar = mediaView
			} else {
				userViews[singleIdx].Avatar = mediaView
			}
		}
	} else if totalAvatars > 1 {
		avatarReqs := make([]media_service.AvatarMediaRequest, 0, totalAvatars)
		if l1Data.UsersErr == nil {
			for _, u := range l1Data.Users {
				if u.ProfilePictureID > 0 {
					avatarReqs = append(avatarReqs, media_service.AvatarMediaRequest{
						MediaID:  u.ProfilePictureID,
						AuthorID: u.ID,
					})
				}
			}
		}
		if l1Data.CommErr == nil {
			for _, c := range l1Data.Communities {
				if c.ProfilePictureID > 0 {
					avatarReqs = append(avatarReqs, media_service.AvatarMediaRequest{
						MediaID:  c.ProfilePictureID,
						AuthorID: c.ID,
					})
				}
			}
		}

		avatarViews, avatarErrs := media_service.GenerateAvatarViewsBatch(ctx, avatarReqs, callerID)
		pos := 0
		if l1Data.UsersErr == nil {
			for i, u := range l1Data.Users {
				if u.ProfilePictureID > 0 {
					if pos < len(avatarErrs) && avatarErrs[pos] == nil {
						userViews[i].Avatar = avatarViews[pos]
					}
					pos++
				}
			}
		}
		if l1Data.CommErr == nil {
			for i, c := range l1Data.Communities {
				if c.ProfilePictureID > 0 {
					if pos < len(avatarErrs) && avatarErrs[pos] == nil {
						commViews[i].Avatar = avatarViews[pos]
					}
					pos++
				}
			}
		}
	}

	return search_models.AutocompleteTextOutput{
		Users:       search_models.UserSearchOutput{Users: userViews},
		Communities: search_models.CommunitySearchOutput{Communities: commViews},
	}, nil
}
