package feed_service

import (
	"context"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/feed_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/post_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/repost_models"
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
func GetFeed(ctx context.Context, callerID int64, input feed_models.GetFeedInput) ([]feed_models.FeedItem, int, string, error) {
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
		numan_log.Warn(ctx).Err(errSched).Dep(numan_log.DepRedis).Msg("feed_warmup_schedule_failed")
	}

	// ── ÉTAPE 1 : Rapatriement du Graphe Social & Langue (O(1) L1) ────────
	tm := algorithm_service.FeedTimingFromContext(ctx)
	tProfile := time.Now()
	friendIDsList, errFriends := cache_service.GetSpeedFriends(ctx, callerID)
	if errFriends != nil {
		numan_log.Warn(ctx).Err(errFriends).Dep(numan_log.DepRedis).Msg("feed_friends_l1_read_failed")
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
	if tm != nil {
		elapsed := time.Since(tProfile)
		tm.Record(func(t *algorithm_service.FeedTimingBreakdown) { t.FeedProfileLookup += elapsed })
	}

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
			LangWeights:    profile.LangWeights,
		},
		IsForce: isManualRefresh,
	}

	// ── ÉTAPE 4 : Boucle d'hydratation sécurisée (Remplissage strict) ─────
	var hydratedFeed []feed_models.FeedItem
	seenFeedPostIDs := make(map[int64]struct{}, variables.FeedPageSize)
	missingPostsCount := variables.FeedPageSize
	currentScrollIndex := input.LastSeenIndex

	for missingPostsCount > 0 {
		refreshOptions.LastSeenIndex = currentScrollIndex
		refreshOptions.FetchCount = missingPostsCount

		// Extraction via les Tampons Tournants A/B/C (avec contexte de republication)
		tDist := time.Now()
		fetchedCandidates, err := algorithm_service.HandlePullToRefreshWithContext(ctx, refreshOptions)
		if tm != nil {
			elapsed := time.Since(tDist)
			tm.Record(func(t *algorithm_service.FeedTimingBreakdown) { t.DistributorTotal += elapsed })
		}
		// Empêche le déclenchement répété du mode Force lors des itérations suivantes de la boucle d'hydratation
		if refreshOptions.IsForce {
			refreshOptions.IsForce = false
			currentScrollIndex = 0
		}
		if err != nil || len(fetchedCandidates) == 0 {
			break // ZSET épuisé, on arrête l'hydratation
		}

		fetchedIDs := make([]int64, 0, len(fetchedCandidates))
		repostCtxByPostID := make(map[int64]*repost_models.RepostContext)
		for _, cand := range fetchedCandidates {
			fetchedIDs = append(fetchedIDs, cand.PostID)
			if cand.RepostContext != nil {
				repostCtxByPostID[cand.PostID] = cand.RepostContext
			}
		}

		// Hydratation riche (Média HMAC, Commentaires, Pseudos, Visibilité, IsReposted)
		tHydrate := time.Now()
		richPostsData, err := post_service.GetPosts(ctx, callerID, post_models.GetPostInput{
			PostIDs: fetchedIDs,
		})
		if tm != nil {
			elapsed := time.Since(tHydrate)
			tm.Record(func(t *algorithm_service.FeedTimingBreakdown) { t.PostHydration += elapsed })
		}
		if err != nil {
			// Error already wrapped by post_service.GetPosts; propagate it without wrapping again.
			return nil, 0, "", err
		}

		// Filtrage absolu des trous de visibilité (Soft Deletes, posts privés/bloqués sur repost) et déduplication
		for _, postView := range richPostsData {
			if postView.Error != "" || postView.Data.ID == 0 {
				continue
			}
			if _, dup := seenFeedPostIDs[postView.PostID]; dup {
				continue
			}
			// Blocage bidirectionnel lecteur -> auteur original
			if postView.Data.UserID != callerID &&
				cache_service.RelationValue(ctx, callerID, postView.Data.UserID) == variables.RelationStateBlocked {
				continue
			}
			rc := repostCtxByPostID[postView.PostID]
			// Un post issu d'un repost ne doit jamais être exposé s'il n'est plus public
			if rc != nil && postView.Data.Visibility != variables.PostVisibilityAll {
				continue
			}
			seenFeedPostIDs[postView.PostID] = struct{}{}
			hydratedFeed = append(hydratedFeed, feed_models.FeedItem{
				Post:          postView,
				RepostContext: rc,
			})
		}

		currentScrollIndex += len(fetchedCandidates)
		missingPostsCount = variables.FeedPageSize - len(hydratedFeed)
	}

	// ── ÉTAPE 5 : Rendu Client ────────────────────────────────────────────
	if len(hydratedFeed) == 0 {
		return []feed_models.FeedItem{}, input.LastSeenIndex, "A", numan_error.NewNotFound(numan_error.CodeNotFound, "Aucun post disponible ou visible.", nil)
	}

	// Récupération de la lettre du tampon actif (A, B ou C) pour le debug client
	feedState, errState := algorithm_service.GetUserFeedState(ctx, callerID)
	if errState != nil {
		numan_log.Warn(ctx).Err(errState).Dep(numan_log.DepRedis).Msg("feed_active_buffer_read_failed")
	}
	return hydratedFeed, currentScrollIndex, feedState.ActiveFeed, nil
}
