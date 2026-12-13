package algorithm_service

import (
	"context"
	"math/rand"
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
		if time.Since(feedState.GeneratedAt) >= variables.FeedReloadDelay {

			// Le délai est écoulé : Reset intégral et régénération complète des 3 tampons A, B, C
			feedState.GeneratedAt = domain.NowTime()
			feedState.ActiveFeed = "A"
			feedState.Feeds["A"] = feedData{Seed: rand.Int63(), PostIDs: nil, Fused: false}
			feedState.Feeds["B"] = feedData{Seed: rand.Int63(), PostIDs: nil, Fused: false}
			feedState.Feeds["C"] = feedData{Seed: rand.Int63(), PostIDs: nil, Fused: false}

			seedsArray := [3]int64{feedState.Feeds["A"].Seed, feedState.Feeds["B"].Seed, feedState.Feeds["C"].Seed}
			magasinierBaskets, err := collectCandidates(ctx, opts.UserID, seedsArray, opts.Quotas, opts.PersonalOpts.Lang)
			if err != nil {
				numan_log.Error(ctx).Err(err).Msg("feed_candidates_collect_failed")
				return nil, err
			}

			basketMap := map[string]*candidateBasket{
				"A": magasinierBaskets.FeedA,
				"B": magasinierBaskets.FeedB,
				"C": magasinierBaskets.FeedC,
			}

			for _, feedKey := range []string{"A", "B", "C"} {
				b := basketMap[feedKey]
				var candidateIDs []int64
				if b != nil {
					for _, item := range b.Items {
						candidateIDs = append(candidateIDs, item.PostID)
					}
				}

				personalOpts := opts.PersonalOpts
				personalOpts.CandidateIDs = candidateIDs
				personalOpts.Seed = feedState.Feeds[feedKey].Seed
				personalOpts.StartIndex = 0
				personalOpts.BypassCache = true

				scoredIDs, errScore := buildPersonalizedFeed(ctx, personalOpts)
				if errScore != nil {
					if feedKey == "A" {
						return nil, errScore
					}
					continue
				}

				updatedFeedData := feedState.Feeds[feedKey]
				updatedFeedData.PostIDs = scoredIDs
				if b != nil {
					updatedFeedData.RepostContexts = b.snapshotRepostContexts()
				}
				feedState.Feeds[feedKey] = updatedFeedData
			}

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

		err = saveUserFeedState(ctx, opts.UserID, feedState)
		if err != nil {
			return nil, err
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
		return buildFeedCandidateResults(activeFeedData.PostIDs[opts.LastSeenIndex:endIndex], activeFeedData.RepostContexts), nil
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
		extendedBasket, err := collectSingleBasket(ctx, opts.UserID, activeFeedData.Seed, opts.Quotas, opts.PersonalOpts.Lang)
		if err != nil {
			return nil, err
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
		return nil, err
	}

	// On greffe les nouveaux posts au flux actif existant
	activeFeedData.PostIDs = append(activeFeedData.PostIDs, freshlyScoredFeedIDs...)
	feedState.Feeds[feedState.ActiveFeed] = activeFeedData
	err = saveUserFeedState(ctx, opts.UserID, feedState)
	if err != nil {
		return nil, err
	}

	newTotalPostsInActiveFeed := len(activeFeedData.PostIDs)

	// Sécurité absolue (ex: base de données vide au lancement du projet)
	if newTotalPostsInActiveFeed == 0 {
		return []FeedCandidateResult{}, nil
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
			rotatedBasket, errRot := collectSingleBasket(ctx, opts.UserID, rotatedData.Seed, opts.Quotas, opts.PersonalOpts.Lang)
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

		err = saveUserFeedState(ctx, opts.UserID, feedState)
		if err != nil {
			return nil, err
		}

		// On pioche instantanément le haut du nouveau panier
		rotatedFeedData := feedState.Feeds[feedState.ActiveFeed]
		rotatedFeedIDs := rotatedFeedData.PostIDs
		rotatedEndIndex := opts.FetchCount
		if rotatedEndIndex > len(rotatedFeedIDs) {
			rotatedEndIndex = len(rotatedFeedIDs)
		}
		return buildFeedCandidateResults(rotatedFeedIDs[0:rotatedEndIndex], rotatedFeedData.RepostContexts), nil
	}

	// Renvoi classique du bloc paginé
	finalEndIndex := opts.LastSeenIndex + opts.FetchCount
	if finalEndIndex > newTotalPostsInActiveFeed {
		finalEndIndex = newTotalPostsInActiveFeed // Prévention Out-Of-Bounds
	}

	return buildFeedCandidateResults(activeFeedData.PostIDs[opts.LastSeenIndex:finalEndIndex], activeFeedData.RepostContexts), nil
}
