package cache_service

import (
	"context"
	"strconv"
	"strings"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/auth_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/user_settings_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// CommitSignupStateAndEnqueue persiste en 1 seul aller-retour Redis (ou 2 pipelines parallèles
// en topologie Core/Object séparée) toutes les structures L1 d'un nouvel utilisateur
// (UsersAuth, UserTimeline vide, Session + SessionIndex, UsersLex, UsersLite, UsersLang, UserSettings)
// ainsi que les événements Write-Behind associés.
func CommitSignupStateAndEnqueue(
	ctx context.Context,
	userPayload auth_models.UserPayload,
	sessionPayload auth_models.SessionsPayload,
	settingsPayload user_settings_models.UserSettingsPayload,
	enqueueItems []redis.EnqueueItem,
) redis.SignupCommitResult {
	userBadges := userPayload.Badges
	if userBadges == nil {
		userBadges = lite_models.UserBadges{}
	}

	trustScore := userPayload.TrustScore
	if trustScore == 0 && !userPayload.Banned {
		trustScore = variables.TrustScoreInitial
	}

	userLite := lite_models.UserLiteRequest{
		ID:                      userPayload.ID,
		Username:                userPayload.Username,
		FirstName:               userPayload.FirstName,
		LastName:                userPayload.LastName,
		ProfilePictureID:        userPayload.ProfilePictureID,
		Bio:                     userPayload.Bio,
		Grade:                   userPayload.Grade,
		TrustScore:              trustScore,
		ModeratorTrustScore:     userPayload.ModeratorTrustScore,
		BlameCount:              userPayload.BlameCount,
		QuarantinePostsApproved: userPayload.QuarantinePostsApproved,
		Badges:                  userBadges,
		ConversationPermission:  settingsPayload.Privacy.ConversationPermission,
		AddGroupPermission:      settingsPayload.Privacy.AddGroupPermission,
		HideConnections:         settingsPayload.Privacy.HideConnections,
		ShowOnlineStatus:        settingsPayload.Privacy.ShowOnlineStatus,
		AllowTagging:            settingsPayload.Privacy.AllowTagging,
		AllowMentions:           settingsPayload.Privacy.AllowMentions,
	}

	userIDStr := strconv.FormatInt(userPayload.ID, 10)
	var sessionIndexKey string
	if sessionPayload.UserID != 0 && sessionPayload.FirebaseInstallationID != "" {
		sessionIndexKey = strconv.FormatInt(sessionPayload.UserID, 10) + ":" + sessionPayload.FirebaseInstallationID
	}

	return redis.CommitSignupStateAndEnqueue(ctx, redis.SignupCommitRequest{
		UserID:              userPayload.ID,
		SessionID:           sessionPayload.ID,
		SessionIndexKey:     sessionIndexKey,
		LexEntry:            strings.ToLower(userPayload.Username) + ":" + userIDStr,
		LexGlobalKey:        variables.LexicographicGlobalKey,
		TimelineEmptyMarker: variables.UserTimelineEmptyMarker,
		UserLang:            settingsPayload.DisplayAndContent.Language,
		IndexLang:           !userPayload.Banned && !userPayload.Desactivated,
		UserAuth:            userPayload,
		Session:             sessionPayload,
		UserLite:            userLite,
		UserSettings:        settingsPayload,
		EnqueueItems:        enqueueItems,
	})
}
