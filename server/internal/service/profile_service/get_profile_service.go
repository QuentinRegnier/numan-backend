package profile_service

import (
	"context"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/auth_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/post_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/profile_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/mongo"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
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

	// ── ÉTAPE 1 : MATRICE DE RELATIONS (O(1) EN RAM) ────────────────────────

	if !isSelfProfile {
		profileOutput.RelationViewerToTarget = cache_service.RelationValue(ctx, targetID, callerID)
		profileOutput.RelationTargetToViewer = cache_service.RelationValue(ctx, callerID, targetID)

		// Bouclier de sécurité : si la cible nous a bloqués (-1), on simule une 404 (Shadow ban)
		if profileOutput.RelationTargetToViewer == variables.RelationStateBlocked {
			return profile_models.GetProfileOutput{}, numan_error.NewNotFound(numan_error.CodeNotFound, "Utilisateur introuvable.", nil)
		}
		// Si NOUS l'avons bloqué (RelationViewerToTarget == -1), on laisse passer la requête
		// pour permettre le déblocage via l'UI de l'application.
	}

	// ── ÉTAPE 2 : VÉRIFICATION DE LA VISIBILITÉ DU PROFIL ───────────────────

	// Lecture L1 -> L2 -> L3 pour récupérer les réglages de confidentialité de la cible
	targetSettingsPayload, errSettings := object_cache_service.GetUserSettingsCascade(ctx, targetID)
	if errSettings != nil {
		if appErr, ok := numan_error.AsAppError(errSettings); !ok || appErr.Code != numan_error.CodeNotFound {
			numan_log.Warn(ctx).Err(errSettings).Int64("target_id", targetID).Msg("Impossible de récupérer les paramètres de confidentialité du profil cible")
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
			// Si on rejette, on s'arrête ici : on économise toute la BDD (pas de chargement de posts)
			return profile_models.GetProfileOutput{}, numan_error.NewForbidden(numan_error.CodeForbidden, "Ce profil est privé.", nil)
		}
	}

	// ── ÉTAPE 3 : IDENTITÉ DE L'UTILISATEUR (CASCADE L2 -> L3) ──────────────

	userPayload, errMongo := mongo.MongoLoadUser(ctx, targetID, "", "", "")

	if errMongo != nil || userPayload.ID == 0 {
		var errPg error
		userPayload, errPg = postgres.FuncLoadUser(ctx, targetID, "", "", "")
		if errPg != nil {
			// Error already wrapped by FuncLoadUser; propagate it without wrapping again.
			return profile_models.GetProfileOutput{}, errPg
		}

		if userPayload.ID == 0 {
			return profile_models.GetProfileOutput{}, numan_error.NewNotFound(numan_error.CodeNotFound, "Utilisateur introuvable.", nil)
		}

		// Promotion L3 -> L2 asynchrone (Auto-Guérison)
		go func(u auth_models.UserPayload) {
			bgCtx := context.Background()
			if errQueue := redis.EnqueueDB(bgCtx, u.ID, 0, redis.EntityUser, redis.ActionUpdate, u, redis.TargetMongo); errQueue != nil {
				numan_log.Warn(bgCtx).Err(errQueue).Int64("user_id", u.ID).Msg("Échec de la promotion asynchrone L3->L2 du profil utilisateur")
			}
		}(userPayload)
	}

	// Application : Masquage de la localisation si refusé par l'utilisateur
	censoredLocation := userPayload.Location
	if errSettings == nil && !targetSettingsPayload.Privacy.ShowLocation && !isSelfProfile {
		censoredLocation = ""
	}

	// Application : Masquage du statut en ligne si refusé
	isUserOnline := cache_service.IsUserOnline(ctx, userPayload.ID)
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

	// ── ÉTAPE 4 : AVATAR (GÉNÉRATION DU LIEN HMAC SIGNÉ) ────────────────────

	if userPayload.ProfilePictureID > 0 {
		if avatarView, errMedia := media_service.GenerateMediaViewCascade(ctx, userPayload.ProfilePictureID, targetID, 0, callerID); errMedia == nil {
			profileOutput.Avatar = avatarView
		} else {
			numan_log.Warn(ctx).Err(errMedia).Int64("media_id", userPayload.ProfilePictureID).Int64("target_id", targetID).Msg("Impossible de générer la vue média pour l'avatar du profil")
		}
	}

	// ── ÉTAPE 5 : CONVERSATION DIRECTE (MP) EXISTANTE ───────────────────────

	if !isSelfProfile {
		conversationID, errCache := cache_service.GetDirectConversationCache(ctx, callerID, targetID)
		if errCache == nil && conversationID > 0 {
			profileOutput.DirectConversationID = conversationID
		} else {
			directConversation, errPg := postgres.FuncGetDirectConversation(ctx, callerID, targetID)
			if errPg == nil && directConversation.ID > 0 {
				profileOutput.DirectConversationID = directConversation.ID
			} else if errPg != nil {
				if appErr, ok := numan_error.AsAppError(errPg); !ok || appErr.Code != numan_error.CodeNotFound {
					numan_log.Warn(ctx).Err(errPg).Int64("caller_id", callerID).Int64("target_id", targetID).Msg("Impossible de résoudre la conversation directe L3 pour le profil")
				}
			}
		}
	}

	// ── ÉTAPE 6 : CHARGEMENT DU BATCH DE POSTS ──────────────────────────────

	timelineRequestInput := post_models.GetUserPostsInput{
		TargetUserID: targetID,
		Limit:        input.Limit,
		Offset:       input.Offset,
		Force:        false,
	}

	timelinePostsOutput, errTimeline := post_service.GetUserPosts(ctx, callerID, timelineRequestInput)
	if errTimeline != nil {
		// Error already wrapped by GetUserPosts; propagate it without wrapping again.
		return profileOutput, errTimeline
	}

	if len(timelinePostsOutput) > 0 {
		profileOutput.Posts = timelinePostsOutput

		// ── ÉTAPE 7 : HYDRATATION DES INTERACTIONS DU VIEWER ────────────────

		batchPostIDs := make([]int64, 0, len(timelinePostsOutput))
		for _, post := range timelinePostsOutput {
			batchPostIDs = append(batchPostIDs, post.PostID)
		}

		// Hydratation des Likes du caller
		for _, postID := range batchPostIDs {
			likesRecord, errLikes := postgres.FuncLoadLikes(ctx, 0, postID, callerID, 1, 0)
			if errLikes != nil {
				numan_log.Warn(ctx).Err(errLikes).Int64("post_id", postID).Int64("user_id", callerID).Msg("Impossible de charger l'état de like du post sur le profil")
				continue
			}
			if len(likesRecord) > 0 {
				profileOutput.LikedPostIDs = append(profileOutput.LikedPostIDs, postID)
			}
		}

		// Hydratation des sauvegardes (Saved Posts) du caller
		recentSavedPosts, errSaved := postgres.FuncLoadSavedPostsKeyset(ctx, callerID, nil, nil, 500)
		if errSaved != nil {
			numan_log.Warn(ctx).Err(errSaved).Int64("user_id", callerID).Msg("Impossible de charger les posts sauvegardés du profil")
		}
		savedPostsMap := make(map[int64]bool)
		for _, savedRecord := range recentSavedPosts {
			savedPostsMap[savedRecord.PostID] = true
		}

		for _, postID := range batchPostIDs {
			if savedPostsMap[postID] {
				profileOutput.SavedPostIDs = append(profileOutput.SavedPostIDs, postID)
			}
		}
	}

	return profileOutput, nil
}
