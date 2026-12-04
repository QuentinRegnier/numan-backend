package post_service

import (
	"context"
	"fmt"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/moderation_service"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/compliance_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/post_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/algorithm_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/compliance_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/media_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// ############################################################################
// # SERVICE : CRÉATION D'UNE PUBLICATION (POST)
// ############################################################################

// CreatePost orchestre la publication d'un post en vérifiant les droits
// d'identification, en activant les médias et en calculant le vecteur sémantique.
func CreatePost(ctx context.Context, callerID int64, input post_models.CreatePostInput) (int64, error) {
	// ── ÉTAPE 0 : VÉRIFICATION DE LA CONFORMITÉ DU PAYLOAD  ────────────
	if err := input.Validate(); err != nil {
		// Error already wrapped by post_models.CreatePostInput.Validate; propagate it without wrapping again.
		return -1, err
	}

	// ── ÉTAPE 1 : BOUCLIER DE CONFIDENTIALITÉ (TAGS ET MENTIONS) ────────────

	mentionedUserIDs := pkg.ExtractMentions(input.Content)

	verifyPrivacyPermissions := func(targetUserIDs []int64, permissionType string) error {
		for _, targetID := range targetUserIDs {
			if targetID == callerID {
				continue
			}

			targetUserLite, errLite := cache_service.GetUserLite(ctx, targetID)
			if errLite != nil || targetUserLite.ID == 0 {
				continue // Utilisateur introuvable ignoré silencieusement
			}

			relationState := cache_service.RelationValue(ctx, targetID, callerID)
			if relationState == variables.RelationStateBlocked {
				return numan_error.NewForbidden(numan_error.CodeForbidden, "Action impossible : vous ne pouvez pas identifier un utilisateur qui vous a bloqué.", nil)
			}

			activePermission := targetUserLite.AllowTagging
			if permissionType == "mention" {
				activePermission = targetUserLite.AllowMentions
			}

			isActionAllowed := false
			switch activePermission {
			case variables.TagPermissionEveryone:
				isActionAllowed = true
			case variables.TagPermissionFollowers:
				isActionAllowed = relationState >= 1
			case variables.TagPermissionFriends:
				isActionAllowed = relationState == 2
			case variables.TagPermissionNobody:
				isActionAllowed = false
			}

			if !isActionAllowed {
				return numan_error.NewForbidden(numan_error.CodeForbidden, "Un des utilisateurs identifiés restreint les identifications ou mentions.", nil)
			}
		}
		return nil
	}

	if errTags := verifyPrivacyPermissions(input.Identifiers, "tag"); errTags != nil {
		// Error already wrapped by verifyPrivacyPermissions; propagate it without wrapping again.
		return -1, errTags
	}

	if errMentions := verifyPrivacyPermissions(mentionedUserIDs, "mention"); errMentions != nil {
		// Error already wrapped by verifyPrivacyPermissions; propagate it without wrapping again.
		return -1, errMentions
	}

	currentTime := domain.NowTime()
	newPostID := pkg.GenerateID()

	// ── ÉTAPE 2 : DÉLÉGATION - ACTIVATION DES MÉDIAS & SCORE IA MAX ─────────
	maxMediaIAScore, errMedia := media_service.ActivateMediaBatchWithMaxIAScore(ctx, input.MediaIDs, callerID)
	if errMedia != nil {
		// Error already wrapped by media_service.ActivateMediaBatchWithMaxIAScore; propagate it without wrapping again.
		return -1, errMedia
	}
	allIAScores := append([]float64{maxMediaIAScore}, input.IAScores...)
	postIAScoreMax := moderation_service.AggregateMaxIAScore(allIAScores...)

	// ── ÉTAPE 3 : ÉVALUATION DYNAMIQUE DE LA PRIORITÉ, TRUST SCORE & AUTO-REPORT IA ─
	authorPriorityLevel := 0
	callerTrustScore := variables.TrustScoreInitial
	effectiveVisibility := input.Visibility
	if callerUserLite, errLite := cache_service.GetUserLite(ctx, callerID); errLite == nil {
		gradeToPriorityMap := map[int]int{
			0: 0, 1: 1, 2: 2, 3: 3, 4: 4,
		}
		if priorityValue, exists := gradeToPriorityMap[callerUserLite.Grade]; exists {
			authorPriorityLevel = priorityValue
		}
		if callerUserLite.TrustScore > 0 {
			callerTrustScore = callerUserLite.TrustScore
		}
		if callerTrustScore < variables.TrustThresholdStandard {
			effectiveVisibility = variables.PostVisibilityQuarantine
		}
	}

	// Évaluation combinée (P_ia_max, T_auteur) : déclenche un signalement automatique Robot si R_auto >= seuil
	_, shouldQuarantineAI, _ := moderation_service.EvaluateAndTriggerAutoReport(
		ctx, callerID, callerTrustScore, variables.ReportTargetPost, newPostID, postIAScoreMax,
	)
	if shouldQuarantineAI {
		effectiveVisibility = variables.PostVisibilityQuarantine
	}

	// ── ÉTAPE 4 : OPTIMISATION ALGORITHMIQUE (AUTO-TAG AUTEUR) ──────────────
	authorHashtag := fmt.Sprintf("%s%d", variables.AuthorTagPrefix, callerID)
	isAuthorAlreadyTagged := false
	for _, hashtag := range input.Hashtags {
		if hashtag == authorHashtag {
			isAuthorAlreadyTagged = true
			break
		}
	}
	finalHashtagsList := input.Hashtags
	if !isAuthorAlreadyTagged {
		finalHashtagsList = append(finalHashtagsList, authorHashtag)
	}

	// ── ÉTAPE 4b : RÉSOLUTION DE LA LANGUE DU POST ──────────────────────────
	userSettingsLang := variables.DefaultContentLanguage
	if callerSettings, errSettings := object_cache_service.GetUserSettingsCascade(ctx, callerID); errSettings == nil {
		if variables.IsSupportedLanguage(callerSettings.DisplayAndContent.Language) {
			userSettingsLang = callerSettings.DisplayAndContent.Language
		}
	}
	resolvedLang, errLang := variables.ResolveContentLanguage(input.Lang, input.LangISO, userSettingsLang)
	if errLang != nil {
		return -1, numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "La langue de publication spécifiée n'est pas supportée.", errLang)
	}

	// ── ÉTAPE 5 : ASSEMBLAGE DE L'OBJET POST ────────────────────────────────
	postPayload := post_models.PostPayload{
		ID:                newPostID,
		UserID:            callerID,
		Content:           pkg.CleanStr(input.Content),
		Hashtags:          finalHashtagsList,
		IndirectHashtags:  nil,
		Identifiers:       pkg.SliceUniqueInt64(input.Identifiers),
		MediaIDs:          pkg.SliceUniqueInt64(input.MediaIDs),
		Visibility:        effectiveVisibility,
		PriorityLevel:     authorPriorityLevel,
		Location:          pkg.CleanStr(input.Location),
		CreatedAt:         domain.TimeToMillis(currentTime),
		UpdatedAt:         domain.TimeToMillis(currentTime),
		LikeCount:         0,
		CommentCount:      0,
		ViewCount:         0,
		ReportCount:       0,
		HasMedia:          len(input.MediaIDs) > 0,
		IAScoreMax:        postIAScoreMax,
		VectorVersion:     1,
		TelemetryDwellSum: 0.0,
		TelemetryDwellSq:  0.0,
		TelemetryClicks:   0,
		Lang:              resolvedLang,
	}

	// ── ÉTAPE 6 : VECTORISATION SÉMANTIQUE SYNCHRONE (O(1)) ─────────────────
	postPayload.Vector = algorithm_service.ComputeContentVectorFull(ctx, postPayload, nil)

	if err := postPayload.Validate(); err != nil {
		// Error already wrapped by post_models.PostPayload.Validate; propagate it without wrapping again.
		return -1, err
	}

	// ── ÉTAPE 7 : CACHE REDIS L1 ET INDEXATION TIMELINE ─────────────────────
	if errCache := object_cache_service.SetPostInObjectCache(ctx, postPayload); errCache != nil {
		numan_log.Warn(ctx).Err(errCache).Int64("post_id", newPostID).Msg("Échec de la mise en cache de la publication")
	}

	// Un post en quarantaine (Shadowban) n'apparaît pas dans la timeline publique avant sa validation
	if effectiveVisibility != variables.PostVisibilityQuarantine {
		if errProfile := cache_service.AddPostToUserProfile(ctx, callerID, newPostID, float64(domain.TimeToMillis(currentTime))); errProfile != nil {
			numan_log.Warn(ctx).Err(errProfile).Int64("post_id", newPostID).Int64("user_id", callerID).Msg("Échec de l'indexation du post dans la timeline utilisateur L1")
		}
	}

	// ── ÉTAPE 8 : PERSISTANCE ASYNCHRONE (WRITE-BEHIND) ─────────────────────

	errQueue := redis.EnqueueDB(ctx, newPostID, 0, redis.EntityPost, redis.ActionCreate, postPayload, redis.TargetAll)
	if errQueue != nil {
		numan_log.Error(ctx).Err(errQueue).Int64("post_id", newPostID).Msg("Échec du Write-Behind lors de la création d'un post")
		// Error already wrapped by redis.EnqueueDB; propagate it without wrapping again.
		return -1, errQueue
	}
	compliance_service.RecordLCENEvent(ctx, callerID, 0, compliance_models.LCENActionCreate, compliance_models.LCENEntityPost, newPostID)

	return newPostID, nil
}
