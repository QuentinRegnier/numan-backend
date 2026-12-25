package profile_service

import (
	"context"
	"sync"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/auth_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/media_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/post_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/profile_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/user_settings_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/media_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/post_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// ############################################################################
// # SERVICE : RÉCUPÉRATION GLOBALE DU PROFIL
// ############################################################################

// GetProfile est le Hub central qui orchestre la récupération de toutes
// les strates d'un profil (Identité, Posts, Interactions, Paramètres de confidentialité).
func GetProfile(ctx context.Context, callerID int64, input profile_models.GetProfileInput) (profile_models.GetProfileOutput, error) {
	if callerID <= 0 {
		return profile_models.GetProfileOutput{}, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'identifiant utilisateur est invalide.", nil)
	}
	if err := input.Validate(); err != nil {
		// Error already wrapped by GetProfileInput.Validate; propagate it without wrapping again.
		return profile_models.GetProfileOutput{}, err
	}
	if input.Limit == 0 {
		input.Limit = 20
	}

	// Déduplique les lectures répétées d'un même mediaID (ex: avatar de l'utilisateur
	// présent dans l'en-tête, les posts et les commentaires) strictement durant cette requête HTTP.
	ctx = media_service.WithRequestMediaCache(ctx)

	targetID := input.TargetID
	if targetID == 0 {
		targetID = callerID // Si pas de cible, on charge notre propre profil
	}

	profileOutput := profile_models.GetProfileOutput{
		LikedPostIDs: make([]int64, 0),
		SavedPostIDs: make([]int64, 0),
		Posts:        make([]post_models.GetPostOutput, 0),
	}

	isSelfProfile := callerID == targetID

	// ── ÉTAPES 1, 2, 3, 4(online), 5 & (si self-profile) 6(posts) EN 1 VAGUE PARALLÈLE ──
	// Les contrôles 404 (shadow-ban) et 403 (profil privé) sont évalués strictement
	// avant toute exposition de données ou chargement de posts tiers (aucune fuite).
	// Pour son propre profil (isSelfProfile), aucun blocage ni restriction de confidentialité
	// ne peut s'appliquer : on recouvre donc le chargement des posts avec la vague 1.
	var (
		relViewerToTarget     int
		relTargetToViewer     int
		targetSettingsPayload user_settings_models.UserSettingsPayload
		errSettings           error
		userPayload           auth_models.UserPayload
		errUser               error
		isUserOnline          bool
		directConvID          int64
		selfAvatarView        media_models.MediaView
		timelinePostsOutput   []post_models.GetPostOutput
		errTimeline           error
		wgInit                sync.WaitGroup
	)
	timelineRequestInput := post_models.GetUserPostsInput{
		TargetUserID: targetID,
		Limit:        input.Limit,
		Offset:       input.Offset,
		Force:        false,
	}

	wgInit.Add(3)
	if !isSelfProfile {
		wgInit.Add(2)
		go func() {
			defer wgInit.Done()
			relViewerToTarget, relTargetToViewer = cache_service.BilateralRelationValues(ctx, callerID, targetID)
		}()
		go func() {
			defer wgInit.Done()
			conversationID, errCache := cache_service.GetDirectConversationCache(ctx, callerID, targetID)
			if errCache == nil && conversationID > 0 {
				directConvID = conversationID
				return
			}
			directConversation, errPg := postgres.FuncGetDirectConversation(ctx, callerID, targetID)
			if errPg == nil && directConversation.ID > 0 {
				directConvID = directConversation.ID
			} else if errPg != nil {
				if appErr, ok := numan_error.AsAppError(errPg); !ok || appErr.Code != numan_error.CodeNotFound {
					numan_log.Warn(ctx).Err(errPg).Dep(numan_log.DepPostgres).TargetUserID(targetID).Msg("profile_direct_conversation_l3_resolve_failed")
				}
			}
		}()
	} else {
		wgInit.Add(1)
		go func() {
			defer wgInit.Done()
			timelinePostsOutput, errTimeline = post_service.GetUserPosts(ctx, callerID, timelineRequestInput)
		}()
	}
	go func() {
		defer wgInit.Done()
		targetSettingsPayload, errSettings = object_cache_service.GetUserSettingsCascade(ctx, targetID)
	}()
	go func() {
		defer wgInit.Done()
		userPayload, errUser = cache_service.GetUserAuthCascade(ctx, targetID)
		// Pour son propre profil, aucun blocage/confidentialité ne peut rejeter la requête :
		// on lance immédiatement la génération d'avatar dès la résolution de userPayload afin de
		// la recouvrir entièrement avec GetUserPosts au lieu de l'exécuter après la vague 1.
		if isSelfProfile && errUser == nil && userPayload.ProfilePictureID > 0 {
			if avatarView, errMedia := media_service.GenerateMediaViewCascade(ctx, userPayload.ProfilePictureID, targetID, 0, callerID); errMedia == nil {
				selfAvatarView = avatarView
			} else {
				numan_log.Warn(ctx).Err(errMedia).MediaID(userPayload.ProfilePictureID).TargetUserID(targetID).Msg("profile_avatar_view_generate_failed")
			}
		}
	}()
	go func() {
		defer wgInit.Done()
		isUserOnline = cache_service.IsUserOnline(ctx, targetID)
	}()
	wgInit.Wait()

	if !isSelfProfile {
		profileOutput.RelationViewerToTarget = relViewerToTarget
		profileOutput.RelationTargetToViewer = relTargetToViewer
		// Bouclier de sécurité : si la cible nous a bloqués (-1), on simule une 404 (Shadow ban)
		if profileOutput.RelationTargetToViewer == variables.RelationStateBlocked {
			return profile_models.GetProfileOutput{}, numan_error.NewNotFound(numan_error.CodeNotFound, "Utilisateur introuvable.", nil)
		}
		profileOutput.DirectConversationID = directConvID
	}

	if errSettings != nil {
		if appErr, ok := numan_error.AsAppError(errSettings); !ok || appErr.Code != numan_error.CodeNotFound {
			numan_log.Warn(ctx).Err(errSettings).TargetUserID(targetID).Msg("profile_privacy_settings_load_failed")
		}
	}

	if errSettings == nil && !isSelfProfile {
		canViewProfile := false

		switch targetSettingsPayload.Privacy.ProfileVisibility {
		case variables.ProfileVisibilityPublic:
			canViewProfile = true
		case variables.ProfileVisibilityFollowers:
			canViewProfile = profileOutput.RelationViewerToTarget >= variables.RelationStateFollow
		case variables.ProfileVisibilityFriends:
			canViewProfile = profileOutput.RelationViewerToTarget == variables.RelationStateFriend
		default:
			canViewProfile = true
		}

		if !canViewProfile {
			// Si on rejette, on s'arrête ici : on économise tout le chargement de posts
			return profile_models.GetProfileOutput{}, numan_error.NewForbidden(numan_error.CodeForbidden, "Ce profil est privé.", nil)
		}
	}

	if errUser != nil {
		// Error already wrapped by GetUserAuthCascade; propagate it without wrapping again.
		return profile_models.GetProfileOutput{}, errUser
	}

	// Application : Masquage de la localisation si refusé par l'utilisateur
	censoredLocation := userPayload.Location
	if errSettings == nil && !targetSettingsPayload.Privacy.ShowLocation && !isSelfProfile {
		censoredLocation = ""
	}

	// Application : Masquage du statut en ligne si refusé
	if errSettings == nil && !targetSettingsPayload.Privacy.ShowOnlineStatus && !isSelfProfile {
		isUserOnline = false
	}

	userBadges := userPayload.Badges
	if userBadges == nil {
		userBadges = auth_models.UserBadges{}
	}

	profileOutput.User = auth_models.UserProfileView{
		ID:               userPayload.ID,
		Username:         userPayload.Username,
		FirstName:        userPayload.FirstName,
		LastName:         userPayload.LastName,
		TwoFactorMethod:  userPayload.TwoFactorMethod,
		TwoFactorEnabled: userPayload.TwoFactorEnabled,
		Birthdate:        userPayload.Birthdate,
		Sex:              userPayload.Sex,
		Bio:              userPayload.Bio,
		Grade:            userPayload.Grade,
		Location:         censoredLocation,
		School:           userPayload.School,
		Work:             userPayload.Work,
		Badges:           userBadges,
		CreatedAt:        userPayload.CreatedAt,
		UpdatedAt:        userPayload.UpdatedAt,
		IsOnline:         isUserOnline,
	}

	// ── ÉTAPES 4 (Avatar) & 6 (Posts si tiers) EN PARALLÈLE ────────────────
	if isSelfProfile {
		profileOutput.Avatar = selfAvatarView
	} else {
		var wgContent sync.WaitGroup
		wgContent.Add(1)
		go func() {
			defer wgContent.Done()
			timelinePostsOutput, errTimeline = post_service.GetUserPosts(ctx, callerID, timelineRequestInput)
		}()
		if userPayload.ProfilePictureID > 0 {
			wgContent.Add(1)
			go func() {
				defer wgContent.Done()
				if avatarView, errMedia := media_service.GenerateMediaViewCascade(ctx, userPayload.ProfilePictureID, targetID, 0, callerID); errMedia == nil {
					profileOutput.Avatar = avatarView
				} else {
					numan_log.Warn(ctx).Err(errMedia).MediaID(userPayload.ProfilePictureID).TargetUserID(targetID).Msg("profile_avatar_view_generate_failed")
				}
			}()
		}
		wgContent.Wait()
	}

	if errTimeline != nil {
		// Error already wrapped by GetUserPosts; propagate it without wrapping again.
		return profileOutput, errTimeline
	}

	var (
		likedPostIDs []int64
		errLikes     error
		savedPostIDs []int64
		errSaved     error
		wgFinal      sync.WaitGroup
	)

	if len(timelinePostsOutput) > 0 {
		profileOutput.Posts = timelinePostsOutput

		// ── ÉTAPE 7 : HYDRATATION DES INTERACTIONS DU VIEWER ────────────────
		batchPostIDs := make([]int64, 0, len(timelinePostsOutput))
		for _, post := range timelinePostsOutput {
			batchPostIDs = append(batchPostIDs, post.PostID)
		}

		wgFinal.Add(2)
		go func() {
			defer wgFinal.Done()
			likedPostIDs, errLikes = postgres.FuncCheckUserLikesBatch(ctx, 0, callerID, batchPostIDs)
		}()
		go func() {
			defer wgFinal.Done()
			savedPostIDs, errSaved = postgres.FuncCheckSavedPostsBatch(ctx, callerID, batchPostIDs)
		}()
	}
	wgFinal.Wait()

	if len(timelinePostsOutput) > 0 {
		if errLikes != nil {
			numan_log.Warn(ctx).Err(errLikes).Dep(numan_log.DepPostgres).Msg("profile_post_like_state_load_failed")
		} else if len(likedPostIDs) > 0 {
			profileOutput.LikedPostIDs = likedPostIDs
		}

		if errSaved != nil {
			numan_log.Warn(ctx).Err(errSaved).Dep(numan_log.DepPostgres).Msg("profile_saved_posts_load_failed")
		} else if len(savedPostIDs) > 0 {
			profileOutput.SavedPostIDs = savedPostIDs
		}
	}

	return profileOutput, nil
}
