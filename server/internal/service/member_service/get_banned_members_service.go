package member_service

import (
	"context"
	"sync"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/auth_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/media_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/member_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/media_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/security_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// ############################################################################
// # SERVICE : LISTE DES MEMBRES BANNIS
// ############################################################################

// GetBannedMembers retourne la liste paginée des utilisateurs bannis d'une conversation.
func GetBannedMembers(ctx context.Context, callerID int64, input member_models.GetBannedMembersInput) (member_models.GetBannedMembersOutput, error) {
	if callerID <= 0 {
		return member_models.GetBannedMembersOutput{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'identifiant utilisateur est invalide.", nil)
	}
	if err := input.Validate(); err != nil {
		// Error already wrapped by input.Validate; propagate it without wrapping again.
		return member_models.GetBannedMembersOutput{}, err
	}
	if input.Limit == 0 {
		input.Limit = 50
	}

	// ── ÉTAPE 1 : CONTRÔLE D'ACCÈS ZERO-TRUST ────────────────────────────────
	callerMemberPayload, errSecurity := security_service.LeftMemberRoleCheck(ctx, input.ConversationID, callerID)
	if errSecurity != nil {
		// Error already wrapped by security_service.LeftMemberRoleCheck; propagate it without wrapping again.
		return member_models.GetBannedMembersOutput{}, errSecurity
	}

	if callerMemberPayload.Role < variables.MemberRoleAdmin {
		return member_models.GetBannedMembersOutput{}, numan_error.NewForbidden(numan_error.CodeForbidden, "Seuls les administrateurs ont accès à la liste des utilisateurs bannis.", nil)
	}

	// ── ÉTAPE 2 : RÉCUPÉRATION DIRECTE DEPUIS POSTGRESQL (L3) ───────────────
	// Note architecturale : Les utilisateurs bannis ne sont pas conservés dans le cache volatil (L1)
	// pour économiser la RAM, on interroge donc directement le stockage à froid.
	bannedMembersPayloads, errPg := postgres.FuncLoadMembersByRolePaginated(ctx, input.ConversationID, variables.MemberRoleBanned, input.Limit, input.Offset)
	if errPg != nil {
		// Error already wrapped by postgres.FuncLoadMembersByRolePaginated; propagate it without wrapping again.
		return member_models.GetBannedMembersOutput{}, errPg
	}

	// ── ÉTAPE 3 : HYDRATATION EN MASSE DES PROFILS (BATCH L1 + PARALLÈLE) ───
	bannedUsersViews := make([]member_models.BannedUserView, 0, len(bannedMembersPayloads))
	if len(bannedMembersPayloads) > 0 {
		userIDs := make([]int64, len(bannedMembersPayloads))
		for i, p := range bannedMembersPayloads {
			userIDs[i] = p.UserID
		}
		var (
			usersData   []lite_models.UserLiteRequest
			usersFound  []bool
			onlineFlags []bool
			wgHydrate   sync.WaitGroup
		)
		wgHydrate.Add(2)
		go func() {
			defer wgHydrate.Done()
			usersData, usersFound = cache_service.GetUsersLiteSlice(ctx, userIDs)
		}()
		go func() {
			defer wgHydrate.Done()
			onlineFlags = cache_service.AreUsersOnlineSlice(ctx, userIDs)
		}()
		wgHydrate.Wait()

		avatarReqs := make([]media_service.AvatarMediaRequest, 0, len(bannedMembersPayloads))
		avatarIdx := make([]int, len(bannedMembersPayloads))
		for i, bannedMemberPayload := range bannedMembersPayloads {
			avatarIdx[i] = -1
			if usersFound[i] && usersData[i].ProfilePictureID > 0 {
				avatarIdx[i] = len(avatarReqs)
				avatarReqs = append(avatarReqs, media_service.AvatarMediaRequest{
					MediaID:  usersData[i].ProfilePictureID,
					AuthorID: bannedMemberPayload.UserID,
				})
			}
		}

		var avatarViews []media_models.MediaView
		var avatarErrs []error
		if len(avatarReqs) > 0 {
			avatarViews, avatarErrs = media_service.GenerateAvatarViewsBatch(ctx, avatarReqs, callerID)
		}

		for i, bannedMemberPayload := range bannedMembersPayloads {
			if !usersFound[i] {
				continue
			}
			var userAvatarView media_models.MediaView
			if idx := avatarIdx[i]; idx >= 0 && avatarErrs[idx] == nil {
				userAvatarView = avatarViews[idx]
			}

			bannedUsersViews = append(bannedUsersViews, member_models.BannedUserView{
				UserLiteView: auth_models.UserLiteView{
					User:     usersData[i],
					Avatar:   userAvatarView,
					IsOnline: onlineFlags[i],
				},
				BanDate: bannedMemberPayload.UpdatedAt, // L'UpdatedAt correspond à la date d'application de la sanction
			})
		}
	}

	return member_models.GetBannedMembersOutput{
		BannedUsers: bannedUsersViews,
	}, nil
}
