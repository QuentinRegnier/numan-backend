package member_service

import (
	"context"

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
// # SERVICE : LISTE DES MEMBRES BANNIS (DTO SPÉCIALISÉ SANS FUITE PRIVÉE, NL-11)
// ############################################################################

// GetBannedMembers retourne la liste paginée des utilisateurs bannis d'une conversation
// via ConversationMemberModerationDTO (zéro lecture présence Redis inutile, zéro fuite
// trust_score / moderator_trust_score / blame_count / quarantine_posts_approved / is_online).
func GetBannedMembers(ctx context.Context, callerID int64, input member_models.GetBannedMembersInput) (member_models.GetBannedMembersOutput, error) {
	if callerID <= 0 {
		return member_models.GetBannedMembersOutput{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'identifiant utilisateur est invalide.", nil)
	}
	if err := input.Validate(); err != nil {
		return member_models.GetBannedMembersOutput{}, err
	}
	if input.Limit == 0 {
		input.Limit = member_models.GetBannedMembersDefaultLimit
	}

	// ── ÉTAPE 1 : CONTRÔLE D'ACCÈS ZERO-TRUST ────────────────────────────────
	callerMemberPayload, errSecurity := security_service.LeftMemberRoleCheck(ctx, input.ConversationID, callerID)
	if errSecurity != nil {
		return member_models.GetBannedMembersOutput{}, errSecurity
	}

	if callerMemberPayload.Role < variables.MemberRoleAdmin {
		return member_models.GetBannedMembersOutput{}, numan_error.NewForbidden(numan_error.CodeForbidden, "Seuls les administrateurs ont accès à la liste des utilisateurs bannis.", nil)
	}

	// ── ÉTAPE 2 : RÉCUPÉRATION DIRECTE DEPUIS POSTGRESQL (L3) ───────────────
	bannedMembers, errPg := postgres.FuncLoadMemberRoleSummaryPaginated(ctx, input.ConversationID, variables.MemberRoleBanned, input.Limit, input.Offset)
	if errPg != nil {
		return member_models.GetBannedMembersOutput{}, errPg
	}

	// ── ÉTAPE 3 : HYDRATATION MINIMALE (ZÉRO LECTURE PRÉSENCE POUR BANNIS) ──
	bannedUsersViews := make([]member_models.ConversationMemberModerationDTO, 0, len(bannedMembers))
	if len(bannedMembers) > 0 {
		userIDs := make([]int64, len(bannedMembers))
		for i, p := range bannedMembers {
			userIDs[i] = p.UserID
		}
		usersData, usersFound := cache_service.GetUsersLiteSlice(ctx, userIDs)

		var avatarReqs []media_service.AvatarMediaRequest
		var avatarIdx []int // 1-based index into avatarReqs; 0 means no avatar
		for i, bannedMember := range bannedMembers {
			if usersFound[i] && usersData[i].ProfilePictureID > 0 {
				if avatarReqs == nil {
					avatarReqs = make([]media_service.AvatarMediaRequest, 0, len(bannedMembers)-i)
					avatarIdx = make([]int, len(bannedMembers))
				}
				avatarReqs = append(avatarReqs, media_service.AvatarMediaRequest{
					MediaID:  usersData[i].ProfilePictureID,
					AuthorID: bannedMember.UserID,
				})
				avatarIdx[i] = len(avatarReqs)
			}
		}

		var avatarViews []media_models.MediaView
		var avatarErrs []error
		if len(avatarReqs) > 0 {
			avatarViews, avatarErrs = media_service.GenerateAvatarViewsBatch(ctx, avatarReqs, callerID)
		}

		for i, bannedMember := range bannedMembers {
			if !usersFound[i] {
				continue
			}
			var userAvatarView media_models.MediaView
			if len(avatarIdx) > 0 {
				if idx := avatarIdx[i]; idx > 0 && avatarErrs[idx-1] == nil {
					userAvatarView = avatarViews[idx-1]
				}
			}

			u := usersData[i]
			bannedUsersViews = append(bannedUsersViews, member_models.ConversationMemberModerationDTO{
				UserID:    u.ID,
				Username:  u.Username,
				FirstName: u.FirstName,
				LastName:  u.LastName,
				Avatar:    userAvatarView,
				BanDate:   bannedMember.UpdatedAt,
			})
		}
	}

	return member_models.GetBannedMembersOutput{
		BannedUsers: bannedUsersViews,
	}, nil
}
