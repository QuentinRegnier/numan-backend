package feed_service

import (
	"context"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/feed_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/post_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/algorithm_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/post_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// GetFeed orchestre la distribution, la rotation (A/B/C), l'élargissement et l'hydratation des posts.
func GetFeed(ctx context.Context, callerID int64, input feed_models.GetFeedInput) ([]post_models.GetPostOutput, int, string, error) {
	if err := input.Validate(); err != nil {
		// Error already wrapped by feed_models.GetFeedInput.Validate; propagate it without wrapping again.
		return nil, 0, "", err
	}
	if callerID <= 0 {
		return nil, 0, "", numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "L'identifiant de l'utilisateur doit être strictement positif.", nil)
	}
	isManualRefresh := input.Force

	// Enregistrement dans la file de Warm-up L1 (prochaine vérification dans 20 min)
	nextWarmupMs := domain.TimeToMillis(domain.NowTime().Add(20 * time.Minute))
	if errSched := redis.FeedSchedule.ZAdd(ctx, "global", float64(nextWarmupMs), callerID); errSched != nil {
		numan_log.Warn(ctx).Err(errSched).Int64("user_id", callerID).Msg("GetFeed: Échec de planification du warm-up L1")
	}

	// ── ÉTAPE 1 : Rapatriement du Graphe Social & Langue (O(1) L1) ────────
	friendIDsList, errFriends := cache_service.GetSpeedFriends(ctx, callerID)
	if errFriends != nil {
		numan_log.Warn(ctx).Err(errFriends).Int64("user_id", callerID).Msg("GetFeed: Échec de lecture de la liste d'amis L1 (dégradation gracieuse)")
	}
	friendIDsMap := make(map[int64]bool, len(friendIDsList))
	for _, friendID := range friendIDsList {
		friendIDsMap[friendID] = true
	}

	userLang := variables.DefaultContentLanguage
	if settings, errSettings := object_cache_service.GetUserSettingsCascade(ctx, callerID); errSettings == nil {
		if variables.IsSupportedLanguage(settings.DisplayAndContent.Language) {
			userLang = settings.DisplayAndContent.Language
		}
	}

	// ── ÉTAPE 2 : Lecture de l'ADN Algorithmique (Télémétrie L1) ──────────
	profile, err := cache_service.GetTelemetryProfile(ctx, callerID)
	if err != nil || profile.ConfidenceScore == 0.0 {
		return nil, 0, "", numan_error.NewNotFound(
			numan_error.CodeTelemetrySyncRequired,
			"No trusted telemetry data available. Please synchronize the profile.",
			nil,
		)
	}

	userVector := profile.Vector
	confidenceScore := profile.ConfidenceScore

	// ── ÉTAPE 3 : Paramétrage du Distributeur et du Magasinier ────────────
	refreshOptions := algorithm_service.RefreshOptions{
		UserID:        callerID,
		LastSeenIndex: input.LastSeenIndex,
		Quotas: algorithm_service.Quotas{
			MaxCandidates: variables.TDDCandidates,
			SocialRatio:   variables.SocialRatio,
			TagRatio:      variables.TagRatio,
			GlobalRatio:   variables.GlobalRatio,
		},
		PersonalOpts: algorithm_service.PersonalizedFeedOptions{
			UserID:         callerID,
			UserVec:        userVector,
			UserConfidence: confidenceScore,
			FriendIDs:      friendIDsMap,
			Date:           domain.NowTime(),
			Limit:          variables.TDDFeedSize,
			Lang:           userLang,
		},
		IsForce: isManualRefresh,
	}

	// ── ÉTAPE 4 : Boucle d'hydratation sécurisée (Remplissage strict) ─────
	var hydratedFeed []post_models.GetPostOutput
	missingPostsCount := variables.FeedPageSize
	currentScrollIndex := input.LastSeenIndex

	for missingPostsCount > 0 {
		refreshOptions.LastSeenIndex = currentScrollIndex
		refreshOptions.FetchCount = missingPostsCount

		// Extraction via les Tampons Tournants A/B/C
		fetchedIDs, err := algorithm_service.HandlePullToRefresh(ctx, refreshOptions)
		// Empêche le déclenchement répété du mode Force lors des itérations suivantes de la boucle d'hydratation
		if refreshOptions.IsForce {
			refreshOptions.IsForce = false
			currentScrollIndex = 0
		}
		if err != nil || len(fetchedIDs) == 0 {
			break // ZSET épuisé, on arrête l'hydratation
		}

		// Hydratation riche (Média HMAC, Commentaires, Pseudos, Visibilité)
		richPostsData, err := post_service.GetPosts(ctx, callerID, post_models.GetPostInput{
			PostIDs: fetchedIDs,
		})
		if err != nil {
			numan_log.Error(ctx).Err(err).Msg("Échec critique lors de l'hydratation des posts du feed")
			// Error already wrapped by post_service.GetPosts; propagate it without wrapping again.
			return nil, 0, "", err
		}

		// Filtrage absolu des trous de visibilité (Soft Deletes)
		for _, postView := range richPostsData {
			if postView.Error == "" && postView.Data.ID != 0 {
				hydratedFeed = append(hydratedFeed, postView)
			}
		}

		currentScrollIndex += len(fetchedIDs)
		missingPostsCount = variables.FeedPageSize - len(hydratedFeed)
	}

	// ── ÉTAPE 5 : Rendu Client ────────────────────────────────────────────
	if len(hydratedFeed) == 0 {
		return []post_models.GetPostOutput{}, input.LastSeenIndex, "A", numan_error.NewNotFound(numan_error.CodeNotFound, "Aucun post disponible ou visible.", nil)
	}

	// Récupération de la lettre du tampon actif (A, B ou C) pour le debug client
	feedState, errState := algorithm_service.GetUserFeedState(ctx, callerID)
	if errState != nil {
		numan_log.Warn(ctx).Err(errState).Int64("user_id", callerID).Msg("GetFeed: Échec de lecture de l'état du tampon actif")
	}
	return hydratedFeed, currentScrollIndex, feedState.ActiveFeed, nil
}
