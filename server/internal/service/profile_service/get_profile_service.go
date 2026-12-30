package profile_service

import (
	"context"
	"sync"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/auth_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/media_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/post_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/profile_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/user_settings_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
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
		likedPostIDs          []int64
		savedPostIDs          []int64
		errInteractions       error
		wgInteractions        sync.WaitGroup
		wgInit                sync.WaitGroup
	)
	defer wgInteractions.Wait()

	startInteractions := func(postIDs []int64) {
		if len(postIDs) == 0 {
			return
		}
		wgInteractions.Add(1)
		go func(ids []int64) {
			defer wgInteractions.Done()
			likedPostIDs, savedPostIDs, errInteractions = postgres.FuncCheckUserPostInteractionsBatch(ctx, callerID, ids)
		}(postIDs)
	}

	timelineRequestInput := post_models.GetUserPostsInput{
		TargetUserID: targetID,
		Limit:        input.Limit,
		Offset:       input.Offset,
		Force:        false,
	}

	// Fast-path Self-Profile 1 RTT L1 (Standalone/Sentinel) : charge en un seul appel Redis
	// UserSettings + UsersAuth + Presence + UserTimeline + Posts + PostComments + Comments + PostRepostsSet.
	if isSelfProfile {
		fastL1 := redis.TryGetSelfProfileFastL1(
			ctx,
			targetID,
			input.Offset,
			input.Limit,
			variables.GetMaxPreviewPostComments(),
			variables.UserTimelineEmptyMarker,
		)
		if fastL1.UsedFastPath {
			isUserOnline = fastL1.IsOnline
			settingsLoaded := false
			if fastL1.SettingsFound {
				if errUn := redis.UnmarshalMsgPackString(fastL1.SettingsRaw, &targetSettingsPayload); errUn == nil && targetSettingsPayload.UserID != 0 {
					settingsLoaded = true
				}
			}
			userLoaded := false
			if fastL1.AuthFound {
				if errUn := redis.UnmarshalMsgPackString(fastL1.AuthRaw, &userPayload); errUn == nil && userPayload.ID != 0 {
					userLoaded = true
				}
			}

			// Déclenche immédiatement la requête PostgreSQL d'interactions dès que la timeline L1 est connue.
			if fastL1.TimelineExists && len(fastL1.PostIDs) > 0 {
				startInteractions(fastL1.PostIDs)
			}

			// Résolution parallèle des éventuels misses L1 (UserSettings, UsersAuth) + avatar self
			// sans jamais bloquer le démarrage de GetUserPostsWithOptions (recouvrement L2/L3 maximal).
			var wgSettings sync.WaitGroup
			var wgUser sync.WaitGroup
			var wgAvatar sync.WaitGroup
			if !settingsLoaded {
				wgSettings.Add(1)
				go func() {
					defer wgSettings.Done()
					targetSettingsPayload, errSettings = object_cache_service.GetUserSettingsCascade(ctx, targetID)
				}()
			}
			if !userLoaded {
				wgUser.Add(1)
				wgAvatar.Add(1)
				go func() {
					defer wgAvatar.Done()
					userPayload, errUser = cache_service.GetUserAuthCascade(ctx, targetID)
					wgUser.Done()
					if errUser == nil && userPayload.ProfilePictureID > 0 {
						if avatarView, errMedia := media_service.GenerateMediaViewCascade(ctx, userPayload.ProfilePictureID, targetID, 0, callerID); errMedia == nil {
							selfAvatarView = avatarView
						} else if appErr, ok := numan_error.AsAppError(errMedia); !ok || appErr.Code != numan_error.CodeNotFound {
							numan_log.Warn(ctx).Err(errMedia).MediaID(userPayload.ProfilePictureID).TargetUserID(targetID).Msg("profile_avatar_view_generate_failed")
						}
					}
				}()
			} else if userPayload.ProfilePictureID > 0 {
				wgAvatar.Add(1)
				go func() {
					defer wgAvatar.Done()
					if avatarView, errMedia := media_service.GenerateMediaViewCascade(ctx, userPayload.ProfilePictureID, targetID, 0, callerID); errMedia == nil {
						selfAvatarView = avatarView
					} else if appErr, ok := numan_error.AsAppError(errMedia); !ok || appErr.Code != numan_error.CodeNotFound {
						numan_log.Warn(ctx).Err(errMedia).MediaID(userPayload.ProfilePictureID).TargetUserID(targetID).Msg("profile_avatar_view_generate_failed")
					}
				}()
			}

			hydrateOpts := &post_service.HydratePostsOptions{
				PreloadedAuthorsReady: func() map[int64]lite_models.UserLiteRequest {
					wgUser.Wait()
					if errUser != nil || userPayload.ID == 0 {
						return nil
					}
					return map[int64]lite_models.UserLiteRequest{
						userPayload.ID: {
							ID:               userPayload.ID,
							Username:         userPayload.Username,
							ProfilePictureID: userPayload.ProfilePictureID,
						},
					}
				},
				PreloadedAvatarReady: func() map[int64]media_models.MediaView {
					wgAvatar.Wait()
					if errUser != nil || userPayload.ID == 0 {
						return nil
					}
					return map[int64]media_models.MediaView{
						userPayload.ID: selfAvatarView,
					}
				},
			}
			if userLoaded && userPayload.ID != 0 {
				hydrateOpts.PreloadedAuthors = map[int64]lite_models.UserLiteRequest{
					userPayload.ID: {
						ID:               userPayload.ID,
						Username:         userPayload.Username,
						ProfilePictureID: userPayload.ProfilePictureID,
					},
				}
			}

			if fastL1.TimelineExists {
				if len(fastL1.PostIDs) == 0 {
					errTimeline = numan_error.NewNotFound(numan_error.CodeNotFound, "Aucune publication trouvée pour cet utilisateur.", nil)
				} else if fastL1.AllPostsFound {
					decodedPosts := make([]post_models.PostPayload, 0, len(fastL1.PostIDs))
					allDecoded := true
					for i := range fastL1.PostIDs {
						var p post_models.PostPayload
						if errUn := redis.UnmarshalMsgPackString(fastL1.PostsRaw[i], &p); errUn != nil || p.ID == 0 {
							allDecoded = false
							break
						}
						decodedPosts = append(decodedPosts, p)
					}
					if allDecoded {
						if fastL1.CoreIncluded {
							repMap := make(map[int64]bool, len(fastL1.PostIDs))
							for i, pid := range fastL1.PostIDs {
								if fastL1.RepostedByPost[i] {
									repMap[pid] = true
								}
							}
							hydrateOpts.PreloadedReposted = repMap
							hydrateOpts.HasPreloadedReposted = true
						}
						commentRawMap := make(map[int64][]string, len(fastL1.PostIDs))
						for i, pid := range fastL1.PostIDs {
							commentRawMap[pid] = fastL1.CommentRawIDs[i]
						}
						hydrateOpts.PreloadedCommentRawIDs = commentRawMap
						hydrateOpts.PreloadedRawComments = fastL1.CommentsByID
						timelinePostsOutput, errTimeline = post_service.GetPostsWithPreloadedOptions(ctx, callerID, decodedPosts, hydrateOpts)
					} else {
						timelinePostsOutput, errTimeline = post_service.GetPostsWithOptions(ctx, callerID, post_models.GetPostInput{PostIDs: fastL1.PostIDs}, hydrateOpts)
					}
				} else {
					timelinePostsOutput, errTimeline = post_service.GetPostsWithOptions(ctx, callerID, post_models.GetPostInput{PostIDs: fastL1.PostIDs}, hydrateOpts)
				}
			} else {
				timelinePostsOutput, errTimeline = post_service.GetUserPostsWithOptions(ctx, callerID, timelineRequestInput, startInteractions, hydrateOpts)
			}

			wgSettings.Wait()
			wgUser.Wait()
			wgAvatar.Wait()
			goto afterInit
		}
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
			timelinePostsOutput, errTimeline = post_service.GetUserPostsWithHook(ctx, callerID, timelineRequestInput, startInteractions)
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
			} else if appErr, ok := numan_error.AsAppError(errMedia); !ok || appErr.Code != numan_error.CodeNotFound {
				numan_log.Warn(ctx).Err(errMedia).MediaID(userPayload.ProfilePictureID).TargetUserID(targetID).Msg("profile_avatar_view_generate_failed")
			}
		}
	}()
	go func() {
		defer wgInit.Done()
		isUserOnline = cache_service.IsUserOnline(ctx, targetID)
	}()
	wgInit.Wait()

afterInit:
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
			opts := &post_service.HydratePostsOptions{
				PreloadedAuthors: map[int64]lite_models.UserLiteRequest{
					userPayload.ID: {
						ID:               userPayload.ID,
						Username:         userPayload.Username,
						ProfilePictureID: userPayload.ProfilePictureID,
					},
				},
			}
			timelinePostsOutput, errTimeline = post_service.GetUserPostsWithOptions(ctx, callerID, timelineRequestInput, startInteractions, opts)
		}()
		if userPayload.ProfilePictureID > 0 {
			wgContent.Add(1)
			go func() {
				defer wgContent.Done()
				if avatarView, errMedia := media_service.GenerateMediaViewCascade(ctx, userPayload.ProfilePictureID, targetID, 0, callerID); errMedia == nil {
					profileOutput.Avatar = avatarView
				} else if appErr, ok := numan_error.AsAppError(errMedia); !ok || appErr.Code != numan_error.CodeNotFound {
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

	if len(timelinePostsOutput) > 0 {
		profileOutput.Posts = timelinePostsOutput

		// ── ÉTAPE 7 : RÉCOLTE DES INTERACTIONS DU VIEWER (LANCÉES EN PARALLÈLE) ─
		wgInteractions.Wait()
		if errInteractions != nil {
			numan_log.Warn(ctx).Err(errInteractions).Dep(numan_log.DepPostgres).Msg("profile_post_interactions_load_failed")
		} else {
			if len(likedPostIDs) > 0 {
				profileOutput.LikedPostIDs = likedPostIDs
			}
			if len(savedPostIDs) > 0 {
				profileOutput.SavedPostIDs = savedPostIDs
			}
		}
	}

	return profileOutput, nil
}
