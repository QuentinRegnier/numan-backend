package algorithm_service

import (
	"context"
	"math/rand"
	"sync"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/repost_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// RefreshOptions encapsule les données de contexte envoyées par le client mobile/web.
type RefreshOptions struct {
	UserID        int64
	LastSeenIndex int
	FetchCount    int // La quantité de posts que le client demande (ex: 50 par page)
	Quotas        Quotas
	PersonalOpts  PersonalizedFeedOptions
	IsForce       bool // True si c'est un Pull-To-Refresh manuel
}

// ############################################################################
// # LE DISTRIBUTEUR (Gestion des Tampons Tournants et du Scroll)
// ############################################################################

// FeedCandidateResult associe un post_id sélectionné par l'algorithme à son éventuel contexte de republication.
type FeedCandidateResult struct {
	PostID        int64
	RepostContext *repost_models.RepostContext
}

func mergeFeedRepostContexts(dst map[int64]repost_models.RepostContext, src map[int64]repost_models.RepostContext) map[int64]repost_models.RepostContext {
	if len(src) == 0 {
		return dst
	}
	if dst == nil {
		dst = make(map[int64]repost_models.RepostContext, len(src))
	}
	for pid, rc := range src {
		existing, exists := dst[pid]
		if !exists {
			actors := make([]int64, len(rc.RepostedByUserIDs))
			copy(actors, rc.RepostedByUserIDs)
			dst[pid] = repost_models.RepostContext{
				RepostID:          rc.RepostID,
				RepostedByUserIDs: actors,
				RepostedAt:        rc.RepostedAt,
			}
			continue
		}
		for _, aid := range rc.RepostedByUserIDs {
			found := false
			for _, cur := range existing.RepostedByUserIDs {
				if cur == aid {
					found = true
					break
				}
			}
			if !found {
				existing.RepostedByUserIDs = append(existing.RepostedByUserIDs, aid)
			}
		}
		if rc.RepostedAt > existing.RepostedAt {
			existing.RepostedAt = rc.RepostedAt
			if rc.RepostID > 0 {
				existing.RepostID = rc.RepostID
			}
		}
		dst[pid] = existing
	}
	return dst
}

func buildFeedCandidateResults(ids []int64, contexts map[int64]repost_models.RepostContext) []FeedCandidateResult {
	res := make([]FeedCandidateResult, 0, len(ids))
	for _, pid := range ids {
		item := FeedCandidateResult{PostID: pid}
		if contexts != nil {
			if rc, ok := contexts[pid]; ok && len(rc.RepostedByUserIDs) > 0 {
				rcCopy := rc
				item.RepostContext = &rcCopy
			}
		}
		res = append(res, item)
	}
	return res
}

// asyncWarmupWg suit les goroutines de pré-chauffage asynchrone des tampons secondaires (B, C)
// afin de permettre aux tests et à l'arrêt gracieux d'attendre leur complétion proprement.
var asyncWarmupWg sync.WaitGroup

// WaitPendingAsyncWarmups bloque jusqu'à la fin des pré-chauffages asynchrones en cours (tampons B/C).
func WaitPendingAsyncWarmups() {
	asyncWarmupWg.Wait()
}

// warmupSecondaryBuffersAsync pré-génère et score les tampons secondaires B et C en arrière-plan
// après que le tampon A a déjà été sauvegardé et renvoyé au client sur /force.
func warmupSecondaryBuffersAsync(parentCtx context.Context, opts RefreshOptions, expectedGeneratedAt time.Time, seedB, seedC int64) {
	bgBase := WithoutFeedTiming(context.WithoutCancel(parentCtx))
	asyncWarmupWg.Add(1)
	go func() {
		defer asyncWarmupWg.Done()
		defer func() {
			if r := recover(); r != nil {
				numan_log.Error(bgBase).Interface("panic", r).Int64(numan_log.LogKeyUserID, opts.UserID).Msg("feed_secondary_warmup_panic")
			}
		}()

		bgCtx, cancel := context.WithTimeout(bgBase, 15*time.Second)
		defer cancel()

		type secondaryResult struct {
			key            string
			scoredIDs      []int64
			repostContexts map[int64]repost_models.RepostContext
			err            error
		}

		targets := [2]struct {
			key  string
			seed int64
		}{
			{key: "B", seed: seedB},
			{key: "C", seed: seedC},
		}

		results := make([]secondaryResult, 2)
		var wg sync.WaitGroup
		for idx, target := range targets {
			wg.Add(1)
			go func(slot int, key string, seed int64) {
				defer wg.Done()
				basket, errCollect := collectSingleBasketMultiLang(withPreloadedTopTags(bgCtx, opts.PersonalOpts.UserTopTags), opts.UserID, seed, opts.Quotas, opts.PersonalOpts.Lang, opts.PersonalOpts.LangWeights)
				if errCollect != nil {
					results[slot] = secondaryResult{key: key, err: errCollect}
					return
				}
				var candidateIDs []int64
				var rCtx map[int64]repost_models.RepostContext
				if basket != nil {
					candidateIDs = make([]int64, 0, len(basket.Items))
					for _, item := range basket.Items {
						candidateIDs = append(candidateIDs, item.PostID)
					}
					rCtx = basket.snapshotRepostContexts()
				}
				pOpts := opts.PersonalOpts
				pOpts.CandidateIDs = candidateIDs
				pOpts.Seed = seed
				pOpts.StartIndex = 0
				pOpts.BypassCache = true

				scoredIDs, errScore := buildPersonalizedFeed(bgCtx, pOpts)
				results[slot] = secondaryResult{
					key:            key,
					scoredIDs:      scoredIDs,
					repostContexts: rCtx,
					err:            errScore,
				}
			}(idx, target.key, target.seed)
		}
		wg.Wait()

		// Garde optimiste : on recharge l'état et on ne met à jour que si aucun autre /force n'a eu lieu.
		currentState, errState := GetUserFeedState(bgCtx, opts.UserID)
		if errState != nil || !currentState.GeneratedAt.Equal(expectedGeneratedAt) {
			return
		}

		changed := false
		for _, r := range results {
			if r.err != nil || len(r.scoredIDs) == 0 {
				continue
			}
			existing := currentState.Feeds[r.key]
			if len(existing.PostIDs) == 0 {
				existing.PostIDs = r.scoredIDs
				existing.RepostContexts = r.repostContexts
				currentState.Feeds[r.key] = existing
				changed = true
			}
		}
		if changed {
			if errSave := saveUserFeedState(bgCtx, opts.UserID, currentState); errSave != nil {
				numan_log.Warn(bgCtx).Err(errSave).Int64(numan_log.LogKeyUserID, opts.UserID).Msg("feed_secondary_warmup_save_failed")
			}
		}
	}()
}

// HandlePullToRefresh gère la consommation du flux, la rotation des paniers et l'amnésie algorithmique.
func HandlePullToRefresh(ctx context.Context, opts RefreshOptions) ([]int64, error) {
	results, err := HandlePullToRefreshWithContext(ctx, opts)
	if err != nil {
		return nil, err
	}
	ids := make([]int64, 0, len(results))
	for _, r := range results {
		ids = append(ids, r.PostID)
	}
	return ids, nil
}

// HandlePullToRefreshWithContext retourne les candidats du Feed enrichis de leur éventuel repost_context.
func HandlePullToRefreshWithContext(ctx context.Context, opts RefreshOptions) ([]FeedCandidateResult, error) {
	results, _, err := HandlePullToRefreshWithContextAndState(ctx, opts)
	return results, err
}

// HandlePullToRefreshWithContextAndState retourne les candidats du Feed ainsi que la lettre
// du tampon actif (A/B/C) afin d'éviter une seconde lecture Redis GetUserFeedState côté appelant.
func HandlePullToRefreshWithContextAndState(ctx context.Context, opts RefreshOptions) (results []FeedCandidateResult, activeFeed string, err error) {
	activeFeed = "A"

	// 1. Chargement ou Initialisation de l'état en RAM
	feedState, err := GetUserFeedState(ctx, opts.UserID)
	if err != nil {
		// Nouvel utilisateur ou Cache expiré : Création d'un état vierge
		feedState = FeedState{
			ActiveFeed: "A",
			Feeds: map[string]feedData{
				"A": {Seed: rand.Int63()},
				"B": {Seed: rand.Int63()},
				"C": {Seed: rand.Int63()},
			},
		}
	}
	activeFeed = feedState.ActiveFeed
	defer func() {
		if feedState.ActiveFeed != "" {
			activeFeed = feedState.ActiveFeed
		}
	}()

	// ─────────────────────────────────────────────────────────────────────────────
	// CAS A : GESTION EXPLICITE DU PULL-TO-REFRESH (/force)
	// ─────────────────────────────────────────────────────────────────────────────
	if opts.IsForce {

		// 1. Capture des posts réellement consommés avant le reset
		activeFeedData := feedState.Feeds[feedState.ActiveFeed]
		var consumedPostIDs []int64
		if opts.LastSeenIndex > 0 && len(activeFeedData.PostIDs) > 0 {
			endIndexForSeen := opts.LastSeenIndex
			if endIndexForSeen > len(activeFeedData.PostIDs) {
				endIndexForSeen = len(activeFeedData.PostIDs)
			}
			consumedPostIDs = append(consumedPostIDs, activeFeedData.PostIDs[0:endIndexForSeen]...)
		}

		// 2. Réinitialisation complète du Cuckoo Filter (Amnésie algorithmique RAM)
		// puis ré-injection immédiate des posts consommés juste avant le Pull-To-Refresh
		service.ResetCuckooFilter(ctx, opts.UserID)
		for _, postID := range consumedPostIDs {
			service.MarkAsSeen(ctx, opts.UserID, postID)
		}
		opts.LastSeenIndex = 0

		// 3. Application des délais anti-spam algorithmiques
		var triggerSecondaryWarmup bool
		var warmupGeneratedAt time.Time
		var warmupSeedB, warmupSeedC int64

		if time.Since(feedState.GeneratedAt) >= variables.FeedReloadDelay {

			// Le délai est écoulé : Reset intégral.
			// Optimisation latence sans perte de qualité : seul le tampon A est généré en synchrone
			// sur le chemin critique ; les tampons B et C sont pré-calculés en arrière-plan.
			feedState.GeneratedAt = domain.NowTime()
			feedState.ActiveFeed = "A"
			seedA := rand.Int63()
			seedB := rand.Int63()
			seedC := rand.Int63()
			feedState.Feeds["A"] = feedData{Seed: seedA, PostIDs: nil, Fused: false}
			feedState.Feeds["B"] = feedData{Seed: seedB, PostIDs: nil, Fused: false}
			feedState.Feeds["C"] = feedData{Seed: seedC, PostIDs: nil, Fused: false}

			tClerk := time.Now()
			ctx = withPreloadedTopTags(ctx, opts.PersonalOpts.UserTopTags)
			basketA, err := collectSingleBasketMultiLang(ctx, opts.UserID, seedA, opts.Quotas, opts.PersonalOpts.Lang, opts.PersonalOpts.LangWeights)
			if tm := FeedTimingFromContext(ctx); tm != nil {
				elapsed := time.Since(tClerk)
				tm.Record(func(t *FeedTimingBreakdown) { t.ClerkCollect += elapsed })
			}
			if err != nil {
				numan_log.Error(ctx).Err(err).Msg("feed_candidates_collect_failed")
				return nil, activeFeed, err
			}

			var candidateIDsA []int64
			var repostCtxA map[int64]repost_models.RepostContext
			if basketA != nil {
				candidateIDsA = make([]int64, 0, len(basketA.Items))
				for _, item := range basketA.Items {
					candidateIDsA = append(candidateIDsA, item.PostID)
				}
				repostCtxA = basketA.snapshotRepostContexts()
			}

			personalOptsA := opts.PersonalOpts
			personalOptsA.CandidateIDs = candidateIDsA
			personalOptsA.Seed = seedA
			personalOptsA.StartIndex = 0
			personalOptsA.BypassCache = true

			scoredIDsA, errScore := buildPersonalizedFeed(ctx, personalOptsA)
			if errScore != nil {
				return nil, activeFeed, errScore
			}

			updatedFeedA := feedState.Feeds["A"]
			updatedFeedA.PostIDs = scoredIDsA
			updatedFeedA.RepostContexts = repostCtxA
			feedState.Feeds["A"] = updatedFeedA

			triggerSecondaryWarmup = true
			warmupGeneratedAt = feedState.GeneratedAt
			warmupSeedB = seedB
			warmupSeedC = seedC

		} else {
			// Protection Anti-Spam : On effectue une Rotation Circulaire des paniers existants
			switch feedState.ActiveFeed {
			case "A":
				feedState.ActiveFeed = "B"
			case "B":
				feedState.ActiveFeed = "C"
			case "C":
				feedState.ActiveFeed = "A"
			}
		}

		tSave := time.Now()
		err = saveUserFeedState(ctx, opts.UserID, feedState)
		if tm := FeedTimingFromContext(ctx); tm != nil {
			elapsed := time.Since(tSave)
			tm.Record(func(t *FeedTimingBreakdown) { t.BufferSave += elapsed })
		}
		if err != nil {
			return nil, activeFeed, err
		}
		if triggerSecondaryWarmup {
			warmupSecondaryBuffersAsync(ctx, opts, warmupGeneratedAt, warmupSeedB, warmupSeedC)
		}
		opts.LastSeenIndex = 0 // On force à 0, et on laisse couler vers le bloc de Consommation Normal
	}

	// ─────────────────────────────────────────────────────────────────────────────
	// CAS B : CONSOMMATION DU SCROLL (last_seen_index >= 0)
	// ─────────────────────────────────────────────────────────────────────────────
	activeFeedData := feedState.Feeds[feedState.ActiveFeed]
	totalPostsInActiveFeed := len(activeFeedData.PostIDs)
	remainingPosts := totalPostsInActiveFeed - opts.LastSeenIndex

	// SCENARIO 1 : Le buffer actuel contient assez de posts pour satisfaire la demande client
	if remainingPosts >= opts.FetchCount && opts.FetchCount > 0 {
		endIndex := opts.LastSeenIndex + opts.FetchCount
		return buildFeedCandidateResults(activeFeedData.PostIDs[opts.LastSeenIndex:endIndex], activeFeedData.RepostContexts), feedState.ActiveFeed, nil
	}

	// SCENARIO 2 & 3 : Le buffer est presque vide, il faut l'étendre
	var extendedCandidateIDs []int64

	// Mémorisation des posts actuels pour éviter les doublons lors de la greffe
	alreadyInActiveFeedMap := make(map[int64]struct{}, totalPostsInActiveFeed)
	for _, id := range activeFeedData.PostIDs {
		alreadyInActiveFeedMap[id] = struct{}{}
	}

	if !activeFeedData.Fused {
		// SCENARIO 2 (FUSION) : On recycle le travail en attente des paniers voisins (B et C)
		for feedName, fData := range feedState.Feeds {
			if feedName != feedState.ActiveFeed {
				activeFeedData.RepostContexts = mergeFeedRepostContexts(activeFeedData.RepostContexts, fData.RepostContexts)
				for _, candidateID := range fData.PostIDs {
					if _, alreadyExists := alreadyInActiveFeedMap[candidateID]; !alreadyExists {
						extendedCandidateIDs = append(extendedCandidateIDs, candidateID)
						alreadyInActiveFeedMap[candidateID] = struct{}{}
					}
				}
			}
		}
		activeFeedData.Fused = true
	}

	// SCENARIO 3 (EXTENSION INFINIE) : Si la fusion n'a rien apporté ou était déjà consommée, on ré-interroge Redis
	if len(extendedCandidateIDs) == 0 {
		tClerk := time.Now()
		ctx = withPreloadedTopTags(ctx, opts.PersonalOpts.UserTopTags)
		extendedBasket, err := collectSingleBasketMultiLang(ctx, opts.UserID, activeFeedData.Seed, opts.Quotas, opts.PersonalOpts.Lang, opts.PersonalOpts.LangWeights)
		if tm := FeedTimingFromContext(ctx); tm != nil {
			elapsed := time.Since(tClerk)
			tm.Record(func(t *FeedTimingBreakdown) { t.ClerkCollect += elapsed })
		}
		if err != nil {
			return nil, activeFeed, err
		}

		if extendedBasket != nil {
			activeFeedData.RepostContexts = mergeFeedRepostContexts(activeFeedData.RepostContexts, extendedBasket.snapshotRepostContexts())
		}
		for _, item := range extendedBasket.Items {
			if _, alreadyExists := alreadyInActiveFeedMap[item.PostID]; !alreadyExists {
				extendedCandidateIDs = append(extendedCandidateIDs, item.PostID)
				alreadyInActiveFeedMap[item.PostID] = struct{}{}
			}
		}
	}

	// Passage à la Caissière pour filtrer et scorer cette nouvelle extension
	opts.PersonalOpts.CandidateIDs = extendedCandidateIDs
	opts.PersonalOpts.Seed = activeFeedData.Seed
	opts.PersonalOpts.StartIndex = totalPostsInActiveFeed // Maintient la continuité de la Vague de Sérendipité
	opts.PersonalOpts.BypassCache = true

	freshlyScoredFeedIDs, err := buildPersonalizedFeed(ctx, opts.PersonalOpts)
	if err != nil {
		return nil, activeFeed, err
	}

	// On greffe les nouveaux posts au flux actif existant
	activeFeedData.PostIDs = append(activeFeedData.PostIDs, freshlyScoredFeedIDs...)
	feedState.Feeds[feedState.ActiveFeed] = activeFeedData
	err = saveUserFeedState(ctx, opts.UserID, feedState)
	if err != nil {
		return nil, activeFeed, err
	}

	newTotalPostsInActiveFeed := len(activeFeedData.PostIDs)

	// Sécurité absolue (ex: base de données vide au lancement du projet)
	if newTotalPostsInActiveFeed == 0 {
		return []FeedCandidateResult{}, activeFeed, nil
	}

	// ─────────────────────────────────────────────────────────────────────────────
	// SCENARIO 4 : L'AMNÉSIE (L'utilisateur a consommé 100% du contenu généré)
	// ─────────────────────────────────────────────────────────────────────────────
	if opts.LastSeenIndex >= newTotalPostsInActiveFeed {
		// On le bascule en douceur sur un autre flux (A, B ou C).
		// La nouvelle Seed va re-scorer le contenu et inverser les pics de Dopamine.
		switch feedState.ActiveFeed {
		case "A":
			feedState.ActiveFeed = "B"
		case "B":
			feedState.ActiveFeed = "C"
		case "C":
			feedState.ActiveFeed = "A"
		}

		rotatedData := feedState.Feeds[feedState.ActiveFeed]
		if len(rotatedData.PostIDs) == 0 {
			ctx = withPreloadedTopTags(ctx, opts.PersonalOpts.UserTopTags)
			rotatedBasket, errRot := collectSingleBasketMultiLang(ctx, opts.UserID, rotatedData.Seed, opts.Quotas, opts.PersonalOpts.Lang, opts.PersonalOpts.LangWeights)
			if errRot == nil && rotatedBasket != nil {
				var rotCandidates []int64
				for _, item := range rotatedBasket.Items {
					rotCandidates = append(rotCandidates, item.PostID)
				}
				rotOpts := opts.PersonalOpts
				rotOpts.CandidateIDs = rotCandidates
				rotOpts.Seed = rotatedData.Seed
				rotOpts.StartIndex = 0
				rotOpts.BypassCache = true
				if rotScored, errScore := buildPersonalizedFeed(ctx, rotOpts); errScore == nil {
					rotatedData.PostIDs = rotScored
					rotatedData.RepostContexts = rotatedBasket.snapshotRepostContexts()
					feedState.Feeds[feedState.ActiveFeed] = rotatedData
				}
			}
		}

		tSave := time.Now()
		err = saveUserFeedState(ctx, opts.UserID, feedState)
		if tm := FeedTimingFromContext(ctx); tm != nil {
			elapsed := time.Since(tSave)
			tm.Record(func(t *FeedTimingBreakdown) { t.BufferSave += elapsed })
		}
		if err != nil {
			return nil, activeFeed, err
		}

		// On pioche instantanément le haut du nouveau panier
		rotatedFeedData := feedState.Feeds[feedState.ActiveFeed]
		rotatedFeedIDs := rotatedFeedData.PostIDs
		rotatedEndIndex := opts.FetchCount
		if rotatedEndIndex > len(rotatedFeedIDs) {
			rotatedEndIndex = len(rotatedFeedIDs)
		}
		return buildFeedCandidateResults(rotatedFeedIDs[0:rotatedEndIndex], rotatedFeedData.RepostContexts), feedState.ActiveFeed, nil
	}

	// Renvoi classique du bloc paginé
	finalEndIndex := opts.LastSeenIndex + opts.FetchCount
	if finalEndIndex > newTotalPostsInActiveFeed {
		finalEndIndex = newTotalPostsInActiveFeed // Prévention Out-Of-Bounds
	}

	return buildFeedCandidateResults(activeFeedData.PostIDs[opts.LastSeenIndex:finalEndIndex], activeFeedData.RepostContexts), feedState.ActiveFeed, nil
}
