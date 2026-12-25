package member_service

import (
	"context"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/auth_models"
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
// # SERVICE : LISTE DES MEMBRES RESTREINTS (MUTE)
// ############################################################################

// GetMutedMembers récupère la liste des utilisateurs mutés (Interdiction d'écrire).
// Réservé aux administrateurs (1) et propriétaires (2) du groupe.
func GetMutedMembers(ctx context.Context, callerID int64, input member_models.GetMutedMembersInput) (member_models.GetMutedMembersOutput, error) {
	if callerID <= 0 {
		return member_models.GetMutedMembersOutput{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'identifiant utilisateur est invalide.", nil)
	}
	if err := input.Validate(); err != nil {
		// Error already wrapped by input.Validate; propagate it without wrapping again.
		return member_models.GetMutedMembersOutput{}, err
	}
	if input.Limit == 0 {
		input.Limit = 50
	}

	// ── ÉTAPE 1 : CONTRÔLE D'ACCÈS (SÉCURITÉ ZERO-TRUST) ────────────────────

	callerMemberPayload, errSecurity := security_service.LeftMember(ctx, input.ConversationID, callerID)
	if errSecurity != nil {
		// Error already wrapped by security_service.LeftMember; propagate it without wrapping again.
		return member_models.GetMutedMembersOutput{}, errSecurity
	}
	if callerMemberPayload.Role < variables.MemberRoleAdmin {
		return member_models.GetMutedMembersOutput{}, numan_error.NewForbidden(numan_error.CodeForbidden, "Seuls les administrateurs ont accès à cette liste.", nil)
	}

	// ── ÉTAPE 2 : RÉCUPÉRATION DEPUIS LA SOURCE DE VÉRITÉ (POSTGRESQL L3) ───

	// Note architecturale : Les membres mutés ne sont pas isolés dans le Speed Cache L1.
	// On interroge donc directement le stockage à froid pour filtrer sur "RestrictedUntil".
	mutedRecords, errPg := postgres.FuncLoadMutedMembersPaginated(ctx, input.ConversationID, input.Limit, input.Offset)
	if errPg != nil {
		// Error already wrapped by postgres.FuncLoadMutedMembersPaginated; propagate it without wrapping again.
		return member_models.GetMutedMembersOutput{}, errPg
	}

	// ── ÉTAPE 3 : HYDRATATION EN MASSE VIA SPEED CACHE (BATCH L1) ───────────
	mutedUserViews := make([]member_models.MutedUserView, 0, len(mutedRecords))
	if len(mutedRecords) > 0 {
		userIDs := make([]int64, len(mutedRecords))
		for i, r := range mutedRecords {
			userIDs[i] = r.UserID
		}
		usersLite, usersFound := cache_service.GetUsersLiteSlice(ctx, userIDs)
		onlineFlags := cache_service.AreUsersOnlineSlice(ctx, userIDs)

		for i, record := range mutedRecords {
			if !usersFound[i] {
				continue
			}
			userLiteData := usersLite[i]
			var userAvatarView media_models.MediaView
			if userLiteData.ProfilePictureID > 0 {
				if mediaView, errMedia := media_service.GenerateMediaViewCascade(ctx, userLiteData.ProfilePictureID, record.UserID, 0, callerID); errMedia == nil {
					userAvatarView = mediaView
				}
			}

			mutedUserViews = append(mutedUserViews, member_models.MutedUserView{
				UserLiteView: auth_models.UserLiteView{
					User:     userLiteData,
					Avatar:   userAvatarView,
					IsOnline: onlineFlags[i],
				},
				RestrictedUntil: record.RestrictedUntil,
			})
		}
	}

	return member_models.GetMutedMembersOutput{
		MutedUsers: mutedUserViews,
	}, nil
}
