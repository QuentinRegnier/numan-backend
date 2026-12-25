package algorithm_service

import (
	"context"
	"fmt"
	"math"
	"math/rand"
	"sort"
	"strconv"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/mongo"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/postgres"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// PersonalizedFeedOptions regroupe les paramètres d'entrée du pipeline algorithmique.
type PersonalizedFeedOptions struct {
	UserID         int64           // Identifiant de l'utilisateur cible
	UserVec        []float32       // û ∈ R^224 (normalisé L2) — nil si profil vierge
	UserTopTags    []string        // Tags déjà chargés en amont pour éviter de relire GetTelemetryProfile
	UserConfidence float64         // [0.0, 1.0] — seuil de confiance. Active le LSH si > 0.70
	FriendIDs      map[int64]bool  // Set des amis directs de l'utilisateur (Pour le boost B(u,p))
	Date           time.Time       // Date de référence pour les clés ZSET quotidiennes
	Limit          int             // Taille du feed à générer (Par défaut: 50)
	CandidateIDs   []int64         // Les IDs de posts apportés par le Magasinier (Le panier brut)
	Seed           int64           // La Graine du panier pour le déterminisme
	StartIndex     int             // Index absolu de la Vague de Dopamine (Maintient la courbe au fil du scroll)
	Lang           int             // Langue principale du Magasin (fr=0, en=1, etc.)
	LangWeights    map[int]float64 // Jauge multi-langues adaptative (ex: {FR:0.50, ES:0.30, EN:0.20}) — nil = mono-langue stricte
	BypassCache    bool            // True lors d'un Pull-To-Refresh ou d'une extension de tampon
}

type langAllocation struct {
	Lang   int
	Weight float64
}

// resolveLangAllocations normalise la jauge linguistique en allocations déterministes (somme = 1.0).
// Si weights est vide, retourne strictement {primaryLang: 1.0} (isolation mono-langue rétrocompatible).
func resolveLangAllocations(primaryLang int, weights map[int]float64) []langAllocation {
	normPrimary := variables.NormalizeLangForCache(primaryLang)
	if len(weights) == 0 {
		return []langAllocation{{Lang: normPrimary, Weight: 1.0}}
	}

	allocs := make([]langAllocation, 0, len(weights))
	for code, w := range weights {
		if !variables.IsSupportedLanguage(code) || math.IsNaN(w) || math.IsInf(w, 0) || w <= 0 {
			continue
		}
		if code != normPrimary && w < variables.MultiLangMinActiveWeight {
			continue
		}
		allocs = append(allocs, langAllocation{Lang: code, Weight: w})
	}
	if len(allocs) == 0 {
		return []langAllocation{{Lang: normPrimary, Weight: 1.0}}
	}

	sort.Slice(allocs, func(i, j int) bool {
		if allocs[i].Weight == allocs[j].Weight {
			return allocs[i].Lang < allocs[j].Lang
		}
		return allocs[i].Weight > allocs[j].Weight
	})

	maxLangs := variables.MultiLangMaxActiveLanguages
	//noinspection GoBoolExpressions
	if maxLangs <= 0 {
		maxLangs = 3
	}
	if len(allocs) > maxLangs {
		allocs = allocs[:maxLangs]
	}

	var total float64
	for _, a := range allocs {
		total += a.Weight
	}
	if total <= 1e-12 {
		return []langAllocation{{Lang: normPrimary, Weight: 1.0}}
	}
	for i := range allocs {
		allocs[i].Weight /= total
	}
	return allocs
}

// buildPersonalizedFeed filtre, score et ordonne le panier brut pour créer le feed final.
func buildPersonalizedFeed(ctx context.Context, options PersonalizedFeedOptions) ([]int64, error) {
	tm := FeedTimingFromContext(ctx)
	tCashierStart := time.Now()
	if tm != nil {
		defer func() {
			elapsed := time.Since(tCashierStart)
			tm.Record(func(t *FeedTimingBreakdown) {
				t.CashierCalls++
				t.CashierTotal += elapsed
			})
		}()
	}

	feedSize := options.Limit
	if feedSize <= 0 {
		feedSize = variables.TDDFeedSize // K_feed = 50
	}

	lang := options.Lang
	if !variables.IsValidContentLanguage(lang) {
		lang = variables.DefaultContentLanguage
	}

	// ############################################################################
	// # ÉTAPE A : VÉRIFICATION DU CACHE PRÉ-CALCULÉ
	// ############################################################################

	if !options.BypassCache && options.StartIndex == 0 {
		var cachedFeedIDs []int64
		if err := redis.FeedsPersonalized.GetObject(ctx, options.UserID, &cachedFeedIDs); err == nil && len(cachedFeedIDs) > 0 {
			return cachedFeedIDs, nil
		}
	}

	postIDs := options.CandidateIDs
	if len(postIDs) == 0 {
		return []int64{}, nil
	}

	// ############################################################################
	// # ÉTAPE B : RÉCUPÉRATION DES SCORES DE TENDANCE MONDIAUX (PAR LANGUE)
	// ############################################################################
	tStepB := time.Now()

	dateKey := options.Date.UTC().Format("20060102")
	activeLangs := resolveLangAllocations(lang, options.LangWeights)

	memberStrings := make([]string, len(postIDs))
	for i, id := range postIDs {
		memberStrings[i] = strconv.FormatInt(id, 10)
	}

	// Récupération en masse des scores ZSET depuis chaque magasin linguistique actif
	rawScores := make([]float64, len(postIDs))
	for _, al := range activeLangs {
		dailyTrendSubKey := variables.TrendGlobalDailySubKey(al.Lang, dateKey)
		langScores, errLang := redis.TrendGlobalDaily.ZScores(ctx, dailyTrendSubKey, memberStrings)
		if errLang != nil {
			numan_log.Error(ctx).Err(errLang).Dep(numan_log.DepRedis).Str("daily_trend_key", dailyTrendSubKey).Msg("feed_trend_scores_fetch_failed")
			return nil, errLang
		}
		for i, s := range langScores {
			if s > rawScores[i] {
				rawScores[i] = s
			}
		}
	}

	allZero := true
	for _, s := range rawScores {
		if s != 0 {
			allZero = false
			break
		}
	}
	if allZero && lang == variables.DefaultContentLanguage {
		legacyDailyKey := fmt.Sprintf(variables.RedisKeyTrendGlobalDaily, dateKey)
		if legacyScores, errLegacy := redis.ZScores(ctx, legacyDailyKey, memberStrings); errLegacy == nil {
			rawScores = legacyScores
		}
	}

	trendScoresMap := make(map[int64]float64, len(postIDs))
	for i, id := range postIDs {
		score := rawScores[i]
		if score == 0 {
			// Si le post n'est pas dans le trend (ex: post d'un ami issu de la boîte aux lettres),
			// on lui garantit un score de base neutre pour ne pas le détruire dans la multiplication.
			score = 1.0
		}
		trendScoresMap[id] = score
	}
	if tm != nil {
		elapsed := time.Since(tStepB)
		tm.Record(func(t *FeedTimingBreakdown) { t.CashierZScores += elapsed })
	}

	// ############################################################################
	// # ÉTAPE C : HYDRATATION DES VECTEURS (CASCADE L1 -> L2 -> L3)
	// ############################################################################
	tStepC := time.Now()

	vectorBatchResult, err := redis.ContentVectors.GetMany(ctx, postIDs)
	if err != nil {
		return nil, err
	}

	allCandidates := make([]postCandidate, 0, len(postIDs))
	// Slab contigu unique pour tous les vecteurs 224D : zéro allocation par candidat et localité cache optimale pour MMR.
	vecSlab := make([]float32, len(postIDs)*variables.VectorDimTotal)
	slabIdx := 0

	// 1. Traitement des hits du Cache L1 (RAM)
	for _, id := range postIDs {
		rawData, isFoundInL1 := vectorBatchResult.Found[id]
		if !isFoundInL1 {
			continue // Sera traité par le fallback juste après
		}

		vecSlice := vecSlab[slabIdx : slabIdx+variables.VectorDimTotal : slabIdx+variables.VectorDimTotal]
		authorID, prio, _, ok := decodeContentVectorInto(rawData, vecSlice)
		if !ok {
			continue
		}
		slabIdx += variables.VectorDimTotal

		allCandidates = append(allCandidates, postCandidate{
			PostID:        id,
			AuthorID:      authorID,
			TrendScore:    trendScoresMap[id],
			ContentVec:    vecSlice,
			PriorityLevel: prio,
			MatrixIdx:     len(allCandidates),
		})
	}

	// 2. AUTO-GUÉRISON : Fallback L2 (Mongo) et L3 (Postgres) pour les vecteurs disparus de la RAM
	missingIDs := vectorBatchResult.MissingIDs
	if len(missingIDs) > 0 {
		numan_log.Debug(ctx).Dep(numan_log.DepRedis).Count(len(missingIDs)).Msg("content_vectors_l1_cache_miss")

		// Fallback L2 (Mongo)
		mongoPosts, err := mongo.MongoLoadPosts(ctx, missingIDs)
		if err != nil {
			numan_log.Error(ctx).Err(err).Dep(numan_log.DepMongo).Msg("content_vectors_l2_fetch_failed")
			return nil, err
		}
		foundInMongo := make(map[int64]bool)

		for _, post := range mongoPosts {
			foundInMongo[post.ID] = true
			if len(post.Vector) == variables.VectorDimTotal {
				allCandidates = append(allCandidates, postCandidate{
					PostID:        post.ID,
					AuthorID:      post.UserID,
					TrendScore:    trendScoresMap[post.ID],
					ContentVec:    post.Vector,
					PriorityLevel: post.PriorityLevel,
					MatrixIdx:     len(allCandidates),
				})
				// Auto-guérison asynchrone du L1
				go StoreContentVector(context.Background(), post)
			}
		}

		// Fallback L3 (Postgres) pour ce qui manque toujours
		var stillMissingIDs []int64
		for _, id := range missingIDs {
			if !foundInMongo[id] {
				stillMissingIDs = append(stillMissingIDs, id)
			}
		}

		if len(stillMissingIDs) > 0 {
			pgPosts, err := postgres.FuncLoadPosts(ctx, stillMissingIDs, 1, 0)
			if err != nil {
				numan_log.Error(ctx).Err(err).Dep(numan_log.DepPostgres).Msg("content_vectors_l3_fetch_failed")
				// Error already wrapped by postgres.FuncLoadPosts; propagate it without wrapping again.
				return nil, err
			}
			for _, post := range pgPosts {
				if len(post.Vector) == variables.VectorDimTotal {
					allCandidates = append(allCandidates, postCandidate{
						PostID:        post.ID,
						AuthorID:      post.UserID,
						TrendScore:    trendScoresMap[post.ID],
						ContentVec:    post.Vector,
						PriorityLevel: post.PriorityLevel,
						MatrixIdx:     len(allCandidates),
					})
					// Auto-guérison asynchrone du L1
					go StoreContentVector(context.Background(), post)
				}
			}
		}
	}

	if tm != nil {
		elapsed := time.Since(tStepC)
		tm.Record(func(t *FeedTimingBreakdown) { t.CashierVectors += elapsed })
	}

	if len(allCandidates) == 0 {
		return []int64{}, nil
	}

	// Si l'utilisateur n'a pas de profil vectoriel, on court-circuite le MMR complexe
	if len(options.UserVec) != variables.VectorDimTotal {
		return extractIDsFromCandidates(allCandidates, feedSize), nil
	}

	// ############################################################################
	// # ÉTAPE D : PRÉ-FILTRAGE LSH (Locality-Sensitive Hashing)
	// ############################################################################
	tStepD := time.Now()

	var filteredCandidates []postCandidate

	if options.UserConfidence > variables.TDDLSHConfidenceThreshold {
		lshHash := defaultLSHEngine.computeHash(options.UserVec)
		lshTargetIDSet, err := getLSHCandidateIDs(ctx, lshHash)
		if err != nil {
			numan_log.Error(ctx).Err(err).Dep(numan_log.DepRedis).Msg("lsh_candidates_fetch_failed")
			return nil, err
		}

		filtered := make([]postCandidate, 0, len(lshTargetIDSet))
		for _, candidate := range allCandidates {
			if lshTargetIDSet[candidate.PostID] {
				filtered = append(filtered, candidate)
			}
		}

		// Si le LSH a conservé assez de candidats, on l'utilise
		if len(filtered) >= feedSize*2 {
			filteredCandidates = filtered
		} else {
			filteredCandidates = allCandidates
		}
	} else {
		filteredCandidates = allCandidates
	}
	if tm != nil {
		elapsed := time.Since(tStepD)
		tm.Record(func(t *FeedTimingBreakdown) { t.CashierLSH += elapsed })
	}

	// ############################################################################
	// # ÉTAPE E : ÉVALUATION PERSONNALISÉE R(u,p)
	// ############################################################################
	tStepE := time.Now()

	for i := range filteredCandidates {
		filteredCandidates[i].PersonalScore = computePersonalizedScore(
			filteredCandidates[i].TrendScore,
			options.UserVec,
			filteredCandidates[i].ContentVec,
			filteredCandidates[i].AuthorID,
			options.FriendIDs,
			filteredCandidates[i].PriorityLevel,
		)
	}
	if tm != nil {
		elapsed := time.Since(tStepE)
		tm.Record(func(t *FeedTimingBreakdown) { t.CashierScoring += elapsed })
	}

	// ############################################################################
	// # ÉTAPE F : CONTRÔLE DE DIVERSITÉ (MMR INCRÉMENTAL À LA DEMANDE)
	// ############################################################################
	// Exécution du Maximal Marginal Relevance en O(K·n) sans construire la matrice n×n G,
	// sur un pool étendu (3x feedSize) pour que la Vague de Dopamine dispose de tout le spectre (100% -> 0%).
	tStepFMMR := time.Now()
	mmrPoolSize := feedSize * 3
	if mmrPoolSize > len(filteredCandidates) {
		mmrPoolSize = len(filteredCandidates)
	}
	rankedCandidates := runMMROnDemand(filteredCandidates, variables.TDDLambdaMMR, mmrPoolSize)
	if tm != nil {
		elapsed := time.Since(tStepFMMR)
		tm.Record(func(t *FeedTimingBreakdown) { t.CashierMMR += elapsed })
	}

	// ############################################################################
	// # ÉTAPE G : ORDONNANCEMENT PAR LA VAGUE DE DOPAMINE & SAUPOUDRAGE AMIS
	// ############################################################################

	// La Vague de Dopamine f(x) pioche directement dans la liste classée par pertinence :
	// - f(x) haut (Hook initial + Pics de Dirac) -> début de liste (Bangers)
	// - f(x) moyen/bas (Plateau / Creux)         -> milieu / fin de liste (Ponts & Découverte)
	tStepGDop := time.Now()
	selectedCandidates := orderFeedByDopamineWave(rankedCandidates, feedSize, options.StartIndex)
	if tm != nil {
		elapsed := time.Since(tStepGDop)
		tm.Record(func(t *FeedTimingBreakdown) { t.CashierDopamine += elapsed })
	}

	// Saupoudrage déterministe des posts d'amis directs (garantit leur visibilité sans compétition contre les mega-viraux)
	tStepGFriends := time.Now()
	deterministicRNG := rand.New(rand.NewSource(options.Seed))
	selectedCandidates = sprinkleFriendPosts(selectedCandidates, allCandidates, options.FriendIDs, feedSize, deterministicRNG)
	if tm != nil {
		elapsed := time.Since(tStepGFriends)
		tm.Record(func(t *FeedTimingBreakdown) { t.CashierFriends += elapsed })
	}

	// Extraction de la liste finale d'IDs
	finalFeedIDs := make([]int64, len(selectedCandidates))
	for i, candidate := range selectedCandidates {
		finalFeedIDs[i] = candidate.PostID
	}

	// ############################################################################
	// # ÉTAPE H : SAUVEGARDE ET GARANTIE D'IDEMPOTENCE
	// ############################################################################

	// On fige le calcul initial en RAM pour intercepter les futures requêtes identiques
	if options.StartIndex == 0 {
		tStepH := time.Now()
		err = redis.FeedsPersonalized.SetObject(ctx, options.UserID, finalFeedIDs)
		if tm != nil {
			elapsed := time.Since(tStepH)
			tm.Record(func(t *FeedTimingBreakdown) { t.CashierSave += elapsed })
		}
		if err != nil {
			numan_log.Error(ctx).Err(err).Dep(numan_log.DepRedis).Msg("personalized_feed_cache_save_failed")
			return nil, err
		}
	}

	return finalFeedIDs, nil
}

// InvalidatePersonalizedFeedCache détruit le cache si le vecteur de l'utilisateur a changé drastiquement.
func InvalidatePersonalizedFeedCache(ctx context.Context, userID int64, oldVector, newVector []float32) bool {
	if len(oldVector) != variables.VectorDimTotal || len(newVector) != variables.VectorDimTotal {
		return false
	}

	var sumOfSquares float64
	for i, newVelocity := range newVector {
		difference := float64(newVelocity - oldVector[i])
		sumOfSquares += difference * difference
	}

	// Calcul de l'écart géométrique Euclidien (L2)
	euclideanDelta := math.Sqrt(sumOfSquares)

	if euclideanDelta > variables.TDDDeltaInvalid {
		// Invalidation pure et atomique
		err := redis.FeedsPersonalized.DeleteObject(ctx, userID)
		if err != nil {
			numan_log.Warn(ctx).Err(err).Dep(numan_log.DepRedis).Msg("personalized_feed_cache_invalidate_failed")
			return false
		}
		return true
	}

	return false
}

func extractIDsFromCandidates(candidates []postCandidate, limit int) []int64 {
	if limit <= 0 || len(candidates) == 0 {
		return []int64{}
	}
	if limit > len(candidates) {
		limit = len(candidates)
	}

	maxPerAuthor := variables.FeedMaxPostsPerAuthor
	extractedIDs := make([]int64, 0, limit)
	authorCounts := make(map[int64]int)
	deferred := make([]int64, 0)

	for _, c := range candidates {
		if len(extractedIDs) >= limit {
			break
		}
		if maxPerAuthor > 0 && c.AuthorID > 0 && authorCounts[c.AuthorID] >= maxPerAuthor {
			deferred = append(deferred, c.PostID)
			continue
		}
		extractedIDs = append(extractedIDs, c.PostID)
		if c.AuthorID > 0 {
			authorCounts[c.AuthorID]++
		}
	}

	// Repli souple si la contrainte par auteur n'a pas permis d'atteindre limit
	for _, postID := range deferred {
		if len(extractedIDs) >= limit {
			break
		}
		extractedIDs = append(extractedIDs, postID)
	}

	return extractedIDs
}
