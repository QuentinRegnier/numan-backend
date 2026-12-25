package algorithm_service

import (
	"context"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// ############################################################################
// # LE MAGASINIER : COLLECTE ET EXPANSION SÉMANTIQUE (PAR LANGUE)
// ############################################################################

// collectCandidates construit les 3 paniers (A, B, C) avec leurs ADN respectifs dans la langue cible.
func collectCandidates(ctx context.Context, userID int64, seeds [3]int64, quotas Quotas, lang ...int) (*feedBaskets, error) {
	resolvedLang := variables.DefaultContentLanguage
	if len(lang) > 0 {
		resolvedLang = variables.NormalizeLangForCache(lang[0])
	}
	return collectCandidatesMultiLang(ctx, userID, seeds, quotas, resolvedLang, nil)
}

type basketCollectCacheKey struct{}
type preloadedTopTagsKey struct{}

func withPreloadedTopTags(ctx context.Context, topTags []string) context.Context {
	if len(topTags) == 0 {
		return ctx
	}
	return context.WithValue(ctx, preloadedTopTagsKey{}, topTags)
}

func preloadedTopTagsFromContext(ctx context.Context) ([]string, bool) {
	v, ok := ctx.Value(preloadedTopTagsKey{}).([]string)
	return v, ok && len(v) > 0
}

// basketCollectCache mutualise les appels ZCard et HasSeenBatch entre les 3 paniers parallèles (A/B/C).
type basketCollectCache struct {
	mu    sync.RWMutex
	cards map[string]int64
	seen  map[int64]bool
}

func withBasketCollectCache(ctx context.Context) context.Context {
	if ctx.Value(basketCollectCacheKey{}) != nil {
		return ctx
	}
	return context.WithValue(ctx, basketCollectCacheKey{}, &basketCollectCache{
		cards: make(map[string]int64, 64),
		seen:  make(map[int64]bool, 512),
	})
}

func getBasketCollectCache(ctx context.Context) *basketCollectCache {
	if v, ok := ctx.Value(basketCollectCacheKey{}).(*basketCollectCache); ok {
		return v
	}
	return nil
}

func cachedZCard(ctx context.Context, key string) (int64, error) {
	cc := getBasketCollectCache(ctx)
	if cc == nil {
		return redis.ZCard(ctx, key)
	}
	cc.mu.RLock()
	val, ok := cc.cards[key]
	cc.mu.RUnlock()
	if ok {
		return val, nil
	}
	val, err := redis.ZCard(ctx, key)
	if err != nil {
		return 0, err
	}
	cc.mu.Lock()
	cc.cards[key] = val
	cc.mu.Unlock()
	return val, nil
}

func cachedZCardBatch(ctx context.Context, keys []string) (map[string]int64, error) {
	cc := getBasketCollectCache(ctx)
	if cc == nil {
		return redis.ZCardBatch(ctx, keys)
	}
	out := make(map[string]int64, len(keys))
	missing := make([]string, 0, len(keys))
	cc.mu.RLock()
	for _, k := range keys {
		if v, ok := cc.cards[k]; ok {
			out[k] = v
		} else {
			missing = append(missing, k)
		}
	}
	cc.mu.RUnlock()
	if len(missing) == 0 {
		return out, nil
	}
	fetched, err := redis.ZCardBatch(ctx, missing)
	if err != nil {
		return nil, err
	}
	cc.mu.Lock()
	for k, v := range fetched {
		cc.cards[k] = v
		out[k] = v
	}
	cc.mu.Unlock()
	return out, nil
}

func cachedHasSeenBatch(ctx context.Context, userID int64, ids []int64) map[int64]bool {
	cc := getBasketCollectCache(ctx)
	if cc == nil || len(ids) == 0 {
		return service.HasSeenBatch(ctx, userID, ids)
	}
	out := make(map[int64]bool, len(ids))
	missing := make([]int64, 0, len(ids))
	cc.mu.RLock()
	for _, id := range ids {
		if v, ok := cc.seen[id]; ok {
			if v {
				out[id] = true
			}
		} else {
			missing = append(missing, id)
		}
	}
	cc.mu.RUnlock()
	if len(missing) == 0 {
		return out
	}
	fetched := service.HasSeenBatch(ctx, userID, missing)
	cc.mu.Lock()
	for _, id := range missing {
		v := fetched != nil && fetched[id]
		cc.seen[id] = v
		if v {
			out[id] = true
		}
	}
	cc.mu.Unlock()
	return out
}

// collectCandidatesMultiLang construit les 3 paniers (A, B, C) en ventilant les quotas
// selon la jauge linguistique adaptative (ex: 50% FR / 30% ES / 20% EN).
func collectCandidatesMultiLang(ctx context.Context, userID int64, seeds [3]int64, quotas Quotas, primaryLang int, langWeights map[int]float64) (*feedBaskets, error) {
	if err := quotas.validate(); err != nil {
		// Error already wrapped by Quotas.validate; propagate it without wrapping again.
		return nil, err
	}
	ctx = withBasketCollectCache(ctx)

	allocs := resolveLangAllocations(primaryLang, langWeights)
	baskets := newFeedBaskets(quotas.MaxCandidates, seeds[0], seeds[1], seeds[2])
	socialQuota, _, _ := quotas.getQuotaSizes()

	// ─────────────────────────────────────────────────────────────────────────────
	// ÉTAPE 1 : Le Socle Social (Boîte aux lettres plafonnée par SocialRatio & par auteur)
	// ─────────────────────────────────────────────────────────────────────────────
	_, err := baskets.loadSocialMailbox(ctx, userID, socialQuota)
	if err != nil {
		return nil, err
	}

	// ─────────────────────────────────────────────────────────────────────────────
	// ÉTAPE 2 : Construction d'un Super-Nuage Sémantique par langue active (en parallèle)
	// ─────────────────────────────────────────────────────────────────────────────
	cloudsByLang := make(map[int]map[string]float64, len(allocs))
	if len(allocs) == 1 {
		cloudsByLang[allocs[0].Lang] = buildTagCloud(ctx, userID, allocs[0].Lang)
	} else {
		var cloudMu sync.Mutex
		var cloudWg sync.WaitGroup
		for _, al := range allocs {
			cloudWg.Add(1)
			go func(langCode int) {
				defer cloudWg.Done()
				c := buildTagCloud(ctx, userID, langCode)
				cloudMu.Lock()
				cloudsByLang[langCode] = c
				cloudMu.Unlock()
			}(al.Lang)
		}
		cloudWg.Wait()
	}

	// ──────────────────────────────────────────────────────────────────────────────
	// ÉTAPE 3 : Remplissage Déterministe & Multi-Langues des 3 Paniers EN PARALLÈLE
	// ─────────────────────────────────────────────────────────────────────────────
	var fillWg sync.WaitGroup
	for _, b := range []*candidateBasket{baskets.FeedA, baskets.FeedB, baskets.FeedC} {
		fillWg.Add(1)
		go func(targetBasket *candidateBasket) {
			defer fillWg.Done()
			fillBasketMultiLang(ctx, userID, targetBasket, quotas, allocs, cloudsByLang)
		}(b)
	}
	fillWg.Wait()

	return baskets, nil
}

// collectSingleBasket construit un unique panier avec son ADN strict (Cas d'Extension).
// Utilise la Seed du flux actif pour garantir la continuité de l'identité algorithmique.
func collectSingleBasket(ctx context.Context, userID int64, activeSeed int64, quotas Quotas, lang ...int) (*candidateBasket, error) {
	resolvedLang := variables.DefaultContentLanguage
	if len(lang) > 0 {
		resolvedLang = variables.NormalizeLangForCache(lang[0])
	}
	return collectSingleBasketMultiLang(ctx, userID, activeSeed, quotas, resolvedLang, nil)
}

// collectSingleBasketMultiLang construit un unique panier ventilé selon la jauge linguistique.
func collectSingleBasketMultiLang(ctx context.Context, userID int64, activeSeed int64, quotas Quotas, primaryLang int, langWeights map[int]float64) (*candidateBasket, error) {
	if err := quotas.validate(); err != nil {
		// Error already wrapped by Quotas.validate; propagate it without wrapping again.
		return nil, err
	}
	ctx = withBasketCollectCache(ctx)

	allocs := resolveLangAllocations(primaryLang, langWeights)
	singleBasket := newCandidateBasket(quotas.MaxCandidates, activeSeed)
	socialQuota, _, _ := quotas.getQuotaSizes()
	if _, err := loadSocialMailboxIntoBaskets(ctx, userID, socialQuota, singleBasket); err != nil {
		return nil, err
	}

	cloudsByLang := make(map[int]map[string]float64, len(allocs))
	if len(allocs) == 1 {
		cloudsByLang[allocs[0].Lang] = buildTagCloud(ctx, userID, allocs[0].Lang)
	} else {
		var cloudMu sync.Mutex
		var cloudWg sync.WaitGroup
		for _, al := range allocs {
			cloudWg.Add(1)
			go func(langCode int) {
				defer cloudWg.Done()
				c := buildTagCloud(ctx, userID, langCode)
				cloudMu.Lock()
				cloudsByLang[langCode] = c
				cloudMu.Unlock()
			}(al.Lang)
		}
		cloudWg.Wait()
	}

	fillBasketMultiLang(ctx, userID, singleBasket, quotas, allocs, cloudsByLang)

	return singleBasket, nil
}

// readHashtagLeaderboard lit le leaderboard de hashtags pour une langue avec fallback sur les clés legacy.
func readHashtagLeaderboard(ctx context.Context, lang int, stop int64) ([]redis.ZMember, error) {
	normLang := variables.NormalizeLangForCache(lang)
	if redis.HashtagLeaderboard.IsReady() {
		if data, err := redis.HashtagLeaderboard.ZRevRangeWithScores(ctx, variables.HashtagLeaderboardSubKey(normLang), 0, stop); err == nil && len(data) > 0 {
			return data, nil
		}
		if data, err := redis.HashtagLeaderboard.ZRevRangeWithScores(ctx, "global", 0, stop); err == nil && len(data) > 0 {
			return data, nil
		}
	}
	if redis.Tags.IsReady() {
		if data, err := redis.Tags.ZRevRangeWithScores(ctx, "trending", 0, stop); err == nil && len(data) > 0 {
			return data, nil
		}
	}
	return redis.ZRevRangeWithScores(ctx, variables.RedisKeyHashtagLeaderboard, 0, stop)
}

// ############################################################################
// # CRÉATION DU NUAGE SÉMANTIQUE (L'Effet Pingouin)
// ############################################################################

// buildTagCloud abstrait la création du Super-Nuage sémantique pour éviter la duplication.
// Interroge la télémétrie, le graphe 1-Hop par langue et le leaderboard de la langue.
func buildTagCloud(ctx context.Context, userID int64, lang ...int) map[string]float64 {
	resolvedLang := variables.DefaultContentLanguage
	if len(lang) > 0 {
		resolvedLang = variables.NormalizeLangForCache(lang[0])
	}

	userTelemetryMap := make(map[string]float64)

	// 1. Lecture de la Télémétrie Personnelle (réutilise les TopTags déjà chargés si présents dans ctx)
	var topPersonalTags []string
	var err error
	if preloaded, ok := preloadedTopTagsFromContext(ctx); ok {
		topPersonalTags = preloaded
	} else {
		profile, errProf := cache_service.GetTelemetryProfile(ctx, userID)
		err = errProf
		topPersonalTags = profile.TopTags
	}

	if err == nil && len(topPersonalTags) > 0 {
		var currentWeight = 1.0
		for _, rawTag := range topPersonalTags {
			tag := service.ResolveCanonicalTag(ctx, rawTag, resolvedLang)
			if tag == "" {
				tag = rawTag
			}
			userTelemetryMap[tag] = currentWeight
			currentWeight -= 0.1
			if currentWeight < 0.1 {
				currentWeight = 0.1
			}
		}
	} else {
		// FALLBACK : Si le profil est vierge (Nouvel Utilisateur), on le branche sur le Top de sa langue
		leaderboardData, errLeaderboard := readHashtagLeaderboard(ctx, resolvedLang, 4)
		if errLeaderboard == nil && len(leaderboardData) > 0 {
			var currentWeight = 1.0
			for _, zData := range leaderboardData {
				if tagName, ok := zData.Member.(string); ok && tagName != "" {
					userTelemetryMap[tagName] = currentWeight
					currentWeight -= 0.1
				}
			}
		} else {
			userTelemetryMap["bienvenue"] = 1.0 // Sécurité absolue
		}
	}

	// 1.5 OPTIMISATION "JUSTIN BIEBER" : Injection des auteurs SUIVIS PAR l'utilisateur (out:1 / out:2)
	if followedIDs, errRel := cache_service.GetSpeedFollowingIndex(ctx, userID); errRel == nil && len(followedIDs) > 0 {
		for _, followedID := range followedIDs {
			vipTag := fmt.Sprintf("%s%d", variables.AuthorTagPrefix, followedID)
			userTelemetryMap[vipTag] = 1.0 // Poids maximum pour les créateurs choisis
			vipRepostTag := fmt.Sprintf("%s%d", variables.VIPRepostTagPrefix, followedID)
			userTelemetryMap[vipRepostTag] = 1.0 // Fan-out-on-Read des republications VIP (user:<B_id>)
		}
	}

	// 2. Lecture du Leaderboard de la langue pour le calcul des Multiplicateurs de Viralité
	leaderboardData, err := readHashtagLeaderboard(ctx, resolvedLang, 49)
	if err != nil {
		numan_log.Warn(ctx).Err(err).Dep(numan_log.DepRedis).Int(numan_log.LogKeyLang, resolvedLang).Msg("hashtag_leaderboard_read_failed")
	}
	leaderboardBoostsMap := make(map[string]float64)

	if len(leaderboardData) > 0 {
		maxGlobalScore := leaderboardData[0].Score
		for _, zData := range leaderboardData {
			if maxGlobalScore > 0 {
				if tagName, ok := zData.Member.(string); ok && tagName != "" {
					// Le boost de viralité va de 1.0 à 1.5 selon le score du tag vs le Tag #1 de la langue
					leaderboardBoostsMap[tagName] = 1.0 + (zData.Score / maxGlobalScore * 0.5)
				}
			}
		}
	}

	// 3. Expansion Sémantique (Graphe 1-Hop par langue en 1 RTT batch) et Assemblage du Super-Nuage
	finalTagCloud := make(map[string]float64)
	coreTagsToExpand := make([]string, 0, len(userTelemetryMap))

	for coreTag, personalAffinity := range userTelemetryMap {
		var tagBoost = 1.0
		if val, exists := leaderboardBoostsMap[coreTag]; exists {
			tagBoost = val
		}

		finalTagCloud[coreTag] += personalAffinity * 1.0 * tagBoost

		// Gain CPU : On ne fait pas d'expansion de graphe sur les tags techniques d'auteurs ou de reposts VIP
		if (len(coreTag) > 5 && coreTag[:5] == variables.AuthorTagPrefix) ||
			(len(coreTag) > len(variables.VIPRepostTagPrefix) && coreTag[:len(variables.VIPRepostTagPrefix)] == variables.VIPRepostTagPrefix) {
			continue
		}
		coreTagsToExpand = append(coreTagsToExpand, coreTag)
	}

	relatedBatch := cache_service.GetRelatedTagsLazyBatch(ctx, coreTagsToExpand, resolvedLang)
	for _, coreTag := range coreTagsToExpand {
		personalAffinity := userTelemetryMap[coreTag]
		neighborTags := relatedBatch[strings.ToLower(strings.TrimSpace(coreTag))]
		for neighborTag, edgeWeight := range neighborTags {
			var neighborBoost = 1.0
			if val, exists := leaderboardBoostsMap[neighborTag]; exists {
				neighborBoost = val
			}
			finalTagCloud[neighborTag] += personalAffinity * edgeWeight * neighborBoost
		}
	}

	return finalTagCloud
}

// ############################################################################
// # LE REMPLISSAGE (Gestion du Quota, ADN du Panier & Cascade Cold-Start)
// ############################################################################

// fillBasketMultiLang répartit la capacité restante du panier entre les magasins linguistiques
// actifs proportionnellement aux poids de la jauge adaptative (ex: 50% FR, 30% ES, 20% EN).
func fillBasketMultiLang(ctx context.Context, userID int64, basket *candidateBasket, quotas Quotas, allocs []langAllocation, cloudsByLang map[int]map[string]float64) {
	totalRemaining := basket.Capacity - basket.size()
	if totalRemaining <= 0 || len(allocs) == 0 {
		return
	}
	if len(allocs) == 1 {
		fillBasketForLang(ctx, userID, basket, quotas, cloudsByLang[allocs[0].Lang], allocs[0].Lang, totalRemaining)
		return
	}

	allocated := 0
	for idx, al := range allocs {
		var langCap int
		if idx == len(allocs)-1 {
			langCap = totalRemaining - allocated
		} else {
			langCap = int(math.Round(float64(totalRemaining) * al.Weight))
			if langCap > totalRemaining-allocated {
				langCap = totalRemaining - allocated
			}
		}
		if langCap <= 0 {
			continue
		}
		allocated += langCap
		fillBasketForLang(ctx, userID, basket, quotas, cloudsByLang[al.Lang], al.Lang, langCap)
	}
}

// fillBasket remplit un panier spécifique en respectant les quotas, l'ADN du panier
// (TagVariance, ExplorationExponent, FreshnessBias) et la cascade Cold-Start par langue.
func fillBasket(ctx context.Context, userID int64, basket *candidateBasket, quotas Quotas, initialTagCloud map[string]float64, lang ...int) {
	resolvedLang := variables.DefaultContentLanguage
	if len(lang) > 0 {
		resolvedLang = variables.NormalizeLangForCache(lang[0])
	}
	remainingCapacity := basket.Capacity - basket.size()
	if remainingCapacity <= 0 {
		return
	}
	fillBasketForLang(ctx, userID, basket, quotas, initialTagCloud, resolvedLang, remainingCapacity)
}

func fillBasketForLang(ctx context.Context, userID int64, basket *candidateBasket, quotas Quotas, initialTagCloud map[string]float64, resolvedLang int, remainingCapacity int) {
	if remainingCapacity <= 0 {
		return
	}

	// Application de TagVariance de l'ADN du panier (±15%) entre TagRatio et GlobalRatio,
	// puis redistribution proportionnelle de toute la capacité restante (y compris la part
	// de SocialRatio non consommée par la Mailbox) pour garantir un panier plein à 100%.
	effectiveTagRatio := quotas.TagRatio + basket.Personality.TagVariance
	effectiveGlobalRatio := quotas.GlobalRatio - basket.Personality.TagVariance
	if effectiveTagRatio < 0.05 {
		effectiveTagRatio = 0.05
	}
	if effectiveGlobalRatio < 0.05 {
		effectiveGlobalRatio = 0.05
	}

	nonSocialSum := effectiveTagRatio + effectiveGlobalRatio
	globalTargetQuota := int(math.Round(float64(remainingCapacity) * (effectiveGlobalRatio / nonSocialSum)))
	tagTargetQuota := remainingCapacity - globalTargetQuota
	if globalTargetQuota < 0 {
		globalTargetQuota = 0
	}
	if tagTargetQuota < 0 {
		tagTargetQuota = 0
	}

	now := domain.NowTime().UTC()
	currentDateStr := now.Format("20060102")
	yesterdayDateStr := now.Add(-24 * time.Hour).Format("20060102")
	currentHourStr := now.Format("2006010215")
	year, isoWeek := now.ISOWeek()
	currentWeekStr := fmt.Sprintf("%d-W%02d", year, isoWeek)

	// ─────────────────────────────────────────────────────────────────────────────
	// PHASE 1 : COLLECTE GLOBALE (SÉRENDIPITÉ PURE — HOURLY / DAILY PAR LANGUE)
	// ─────────────────────────────────────────────────────────────────────────────
	successfullyAddedGlobally := fetchGlobalCandidatesForLang(ctx, userID, basket, resolvedLang, currentHourStr, currentDateStr, yesterdayDateStr, globalTargetQuota)

	// Gestion du déficit : si on a épuisé le ZSET global, on reporte la charge sur les tags
	if successfullyAddedGlobally < globalTargetQuota {
		deficit := globalTargetQuota - successfullyAddedGlobally
		tagTargetQuota += deficit
	}

	// ─────────────────────────────────────────────────────────────────────────────
	// PHASE 2 : COLLECTE CIBLÉE (NUAGE DE TAGS PAR LANGUE : DAILY -> WEEKLY)
	// ─────────────────────────────────────────────────────────────────────────────
	workingTagCloud := make(map[string]float64, len(initialTagCloud))
	exp := basket.Personality.ExplorationExponent
	if exp <= 0 {
		exp = 1.0
	}
	for tag, weight := range initialTagCloud {
		workingTagCloud[tag] = math.Pow(weight, exp)
	}

	successfullyAddedFromTags := 0
	currentGraphDepth := 1
	const maxGraphDepth = 2 // 1 = Nuage initial, 2 = Cousins directs (1-Hop). On bloque ensuite.

	for successfullyAddedFromTags < tagTargetQuota && currentGraphDepth <= maxGraphDepth && len(workingTagCloud) > 0 {
		addedThisPass := fetchTagCloudPipelinedForLang(
			ctx,
			userID,
			basket,
			resolvedLang,
			workingTagCloud,
			currentDateStr,
			yesterdayDateStr,
			currentWeekStr,
			tagTargetQuota-successfullyAddedFromTags,
		)
		successfullyAddedFromTags += addedThisPass

		if successfullyAddedFromTags >= tagTargetQuota {
			break
		}

		// EXPANSION DYNAMIQUE (1-Hop dans la langue cible en 1 RTT batch)
		newDiscoveredTags := make(map[string]float64)
		tagsToExpand := make([]string, 0, len(workingTagCloud))
		for tag := range workingTagCloud {
			if (len(tag) > 5 && tag[:5] == variables.AuthorTagPrefix) ||
				(len(tag) > len(variables.VIPRepostTagPrefix) && tag[:len(variables.VIPRepostTagPrefix)] == variables.VIPRepostTagPrefix) {
				continue
			}
			tagsToExpand = append(tagsToExpand, tag)
		}
		relatedMap := cache_service.GetRelatedTagsLazyBatch(ctx, tagsToExpand, resolvedLang)
		for _, tag := range tagsToExpand {
			weight := workingTagCloud[tag]
			neighborTags := relatedMap[strings.ToLower(strings.TrimSpace(tag))]
			for neighborTag, edgeWeight := range neighborTags {
				if _, alreadyExists := workingTagCloud[neighborTag]; !alreadyExists {
					newDiscoveredTags[neighborTag] = weight * edgeWeight * 0.8
				}
			}
		}

		if len(newDiscoveredTags) == 0 || currentGraphDepth >= maxGraphDepth {
			break
		}

		for tag, weight := range newDiscoveredTags {
			workingTagCloud[tag] = weight
		}
		currentGraphDepth++
	}

	// ─────────────────────────────────────────────────────────────────────────────
	// PHASE 3 : CASCADE COLD-START & FALLBACK INTER-LANGUES (DÉFICIT DE L'ÉLÉPHANT)
	// ─────────────────────────────────────────────────────────────────────────────
	// Séquence déterministe :
	// 1. Même langue : TrendGlobalDaily (aujourd'hui / hier)
	// 2. Même langue : RankedPosts strict:recent:{lang}
	// 3. Langues de repli configurées (variables.GetLanguageFallbackChain) : TrendGlobalDaily puis strict:recent
	if successfullyAddedFromTags < tagTargetQuota {
		deficit := tagTargetQuota - successfullyAddedFromTags
		added := fetchGlobalCandidatesForLang(ctx, userID, basket, resolvedLang, currentHourStr, currentDateStr, yesterdayDateStr, deficit)
		deficit -= added

		if deficit > 0 {
			addedRecent := fetchRecentFallbackForLang(ctx, userID, basket, resolvedLang, deficit)
			deficit -= addedRecent
		}

		if deficit > 0 {
			fallbackChain := variables.GetLanguageFallbackChain(resolvedLang)
			for idx, fbLang := range fallbackChain {
				if idx == 0 || fbLang == resolvedLang || deficit <= 0 {
					continue
				}
				addedFb := fetchGlobalCandidatesForLang(ctx, userID, basket, fbLang, currentHourStr, currentDateStr, yesterdayDateStr, deficit)
				deficit -= addedFb
				if deficit > 0 {
					addedFbRecent := fetchRecentFallbackForLang(ctx, userID, basket, fbLang, deficit)
					deficit -= addedFbRecent
				}
			}
		}
	}
}

// fetchGlobalCandidatesForLang pioche dans les ZSETs globaux (Hourly si FreshnessBias l'active, puis Daily aujourd'hui/hier, puis clés legacy).
func fetchGlobalCandidatesForLang(ctx context.Context, userID int64, basket *candidateBasket, lang int, hourStr, dateStr, yesterdayStr string, target int) int {
	if target <= 0 {
		return 0
	}
	added := 0

	// Biais de fraîcheur : si le tirage est inférieur à FreshnessBias, on pioche jusqu'à 50% dans le rayon Horaire
	if basket.Personality.FreshnessBias > 0.5 && redis.TrendGlobalHourly != nil {
		hourlyQuota := target / 2
		if hourlyQuota > 0 {
			hourlyKey := redis.TrendGlobalHourly.Key(variables.TrendGlobalHourlySubKey(lang, hourStr))
			added += basket.fetchDeterministicallyFromZSET(ctx, userID, hourlyKey, hourlyQuota, originGlobal)
		}
	}

	if added < target && redis.TrendGlobalDaily != nil {
		dailyKey := redis.TrendGlobalDaily.Key(variables.TrendGlobalDailySubKey(lang, dateStr))
		added += basket.fetchDeterministicallyFromZSET(ctx, userID, dailyKey, target-added, originGlobal)
	}
	if added < target && yesterdayStr != "" && redis.TrendGlobalDaily != nil {
		yesterdayKey := redis.TrendGlobalDaily.Key(variables.TrendGlobalDailySubKey(lang, yesterdayStr))
		added += basket.fetchDeterministicallyFromZSET(ctx, userID, yesterdayKey, target-added, originGlobal)
	}
	if added < target && lang == variables.DefaultContentLanguage {
		// Fallback clés legacy pour compatibilité ascendante avec les tests existants
		if redis.TrendGlobalDaily != nil {
			added += basket.fetchDeterministicallyFromZSET(ctx, userID, redis.TrendGlobalDaily.Key(dateStr), target-added, originGlobal)
		}
		if added < target {
			legacyGlobalKey := fmt.Sprintf(variables.RedisKeyTrendGlobalDaily, dateStr)
			added += basket.fetchDeterministicallyFromZSET(ctx, userID, legacyGlobalKey, target-added, originGlobal)
		}
	}
	return added
}

// tagZSetCandidateKeys retourne la liste ordonnée des clés ZSET candidates pour un tag donné dans une langue.
func tagZSetCandidateKeys(lang int, tag, dateStr, yesterdayStr, weekStr string) []string {
	keys := make([]string, 0, 6)
	if redis.TrendTagDaily != nil {
		keys = append(keys, redis.TrendTagDaily.Key(variables.TrendTagDailySubKey(lang, tag, dateStr)))
		if yesterdayStr != "" {
			keys = append(keys, redis.TrendTagDaily.Key(variables.TrendTagDailySubKey(lang, tag, yesterdayStr)))
		}
	}
	if redis.TrendTagWeekly != nil {
		keys = append(keys, redis.TrendTagWeekly.Key(variables.TrendTagWeeklySubKey(lang, tag, weekStr)))
	}
	if redis.TagPosts != nil {
		keys = append(keys, redis.TagPosts.Key(variables.TagIndexSubKey(lang, tag)))
	}
	if lang == variables.DefaultContentLanguage {
		if redis.TrendTagDaily != nil {
			keys = append(keys, redis.TrendTagDaily.Key(fmt.Sprintf("%s:%s", tag, dateStr)))
		}
		keys = append(keys, fmt.Sprintf(variables.RedisKeyTrendTagDaily, tag, dateStr))
	}
	return keys
}

// fetchTagCloudPipelinedForLang extrait les candidats de 100% des tags de workingTagCloud
// en 3 RTT Redis au total (1× ZCardBatch + 1× ZRevRangeByRanksMulti + 1× HasSeenBatch)
// sans aucun plafonnement du nombre de tags.
func fetchTagCloudPipelinedForLang(
	ctx context.Context,
	userID int64,
	basket *candidateBasket,
	lang int,
	workingTagCloud map[string]float64,
	dateStr, yesterdayStr, weekStr string,
	remainingTarget int,
) int {
	if remainingTarget <= 0 || len(workingTagCloud) == 0 {
		return 0
	}

	type weightedTag struct {
		tag    string
		weight float64
		keys   []string
	}
	tags := make([]weightedTag, 0, len(workingTagCloud))
	totalWeight := 0.0
	for tag, weight := range workingTagCloud {
		if weight <= 0 {
			continue
		}
		totalWeight += weight
		tags = append(tags, weightedTag{
			tag:    tag,
			weight: weight,
			keys:   tagZSetCandidateKeys(lang, tag, dateStr, yesterdayStr, weekStr),
		})
	}
	if totalWeight <= 0 || len(tags) == 0 {
		return 0
	}

	// Tri déterministe par poids décroissant (tie-break alphabétique)
	sort.Slice(tags, func(i, j int) bool {
		if tags[i].weight != tags[j].weight {
			return tags[i].weight > tags[j].weight
		}
		return tags[i].tag < tags[j].tag
	})

	// 1. Pipeline ZCardBatch sur 100% des clés ZSET de tous les tags (1 seul RTT)
	allKeys := make([]string, 0, len(tags)*4)
	seenKey := make(map[string]struct{}, len(tags)*4)
	for _, wt := range tags {
		for _, k := range wt.keys {
			if _, ok := seenKey[k]; !ok {
				seenKey[k] = struct{}{}
				allKeys = append(allKeys, k)
			}
		}
	}
	cardMap, err := cachedZCardBatch(ctx, allKeys)
	if err != nil {
		numan_log.Warn(ctx).Err(err).Dep(numan_log.DepRedis).Msg("feed_zcard_batch_failed")
		return 0
	}

	// 2. Génération des rangs déterministes (RankSkew) en mémoire pure pour chaque ZSET non-vide
	type tagFetchPlan struct {
		tag        string
		target     int
		keys       []string
		vipActorID int64
	}
	plans := make([]tagFetchPlan, 0, len(tags))
	rankReqs := make([]redis.ZSetRankRequest, 0, len(tags)*2)
	requestedKeySet := make(map[string]struct{}, len(tags)*2)

	for _, wt := range tags {
		targetForTag := int(math.Ceil(float64(remainingTarget) * (wt.weight / totalWeight)))
		if targetForTag <= 0 {
			targetForTag = 1
		}

		// On demande ~1.8x la cible pour absorber les doublons et les posts déjà vus sans 2e RTT
		budget := int(math.Ceil(float64(targetForTag) * 1.8))
		if budget < 2 {
			budget = 2
		}

		var nonEmptyKeys []string
		for _, k := range wt.keys {
			if budget <= 0 {
				break
			}
			totalElements := cardMap[k]
			if totalElements <= 0 {
				continue
			}
			nonEmptyKeys = append(nonEmptyKeys, k)
			if _, alreadyPlanned := requestedKeySet[k]; alreadyPlanned {
				continue
			}
			requestedKeySet[k] = struct{}{}

			want := budget
			if want > int(totalElements) {
				want = int(totalElements)
			}

			ranks := make([]int64, 0, want)
			attempted := make(map[int64]struct{}, want)
			maxAttempts := want * 4
			if maxAttempts < int(totalElements) && int(totalElements) < 64 {
				maxAttempts = int(totalElements) * 3
			}
			for len(ranks) < want && len(attempted) < int(totalElements) && maxAttempts > 0 {
				maxAttempts--
				norm := math.Pow(basket.RandomGen.Float64(), basket.Personality.RankSkew)
				rank := int64(norm * float64(totalElements))
				if rank >= totalElements {
					rank = totalElements - 1
				}
				if _, ok := attempted[rank]; !ok {
					attempted[rank] = struct{}{}
					ranks = append(ranks, rank)
				}
			}
			if len(ranks) > 0 {
				rankReqs = append(rankReqs, redis.ZSetRankRequest{Key: k, Ranks: ranks})
				budget -= len(ranks)
			}
		}

		if len(nonEmptyKeys) == 0 {
			continue
		}

		var vipActorID int64
		if len(wt.tag) > len(variables.VIPRepostTagPrefix) && wt.tag[:len(variables.VIPRepostTagPrefix)] == variables.VIPRepostTagPrefix {
			if parsedActor, errParse := strconv.ParseInt(wt.tag[len(variables.VIPRepostTagPrefix):], 10, 64); errParse == nil && parsedActor > 0 {
				vipActorID = parsedActor
			}
		}
		plans = append(plans, tagFetchPlan{
			tag:        wt.tag,
			target:     targetForTag,
			keys:       nonEmptyKeys,
			vipActorID: vipActorID,
		})
	}

	if len(rankReqs) == 0 {
		return 0
	}

	// 3. Pipeline ZRevRangeByRanksMulti : 1 seul RTT pour tous les tags et ZSETs
	membersByKey, err := redis.ZRevRangeByRanksMulti(ctx, rankReqs)
	if err != nil {
		numan_log.Warn(ctx).Err(err).Dep(numan_log.DepRedis).Msg("feed_zrevrange_multi_failed")
		return 0
	}

	// 4. Dédoublonnage local O(1) + 1 seul appel batch Cuckoo Filter (HasSeenBatch)
	parsedByKey := make(map[string][]int64, len(membersByKey))
	toCheck := make([]int64, 0, remainingTarget*2)
	toCheckSet := make(map[int64]struct{}, remainingTarget*2)

	basket.mutex.RLock()
	isFull := basket.IsFull
	if !isFull {
		for k, rawMembers := range membersByKey {
			ids := pkg.ParseInt64List(rawMembers)
			parsedByKey[k] = ids
			for _, id := range ids {
				if _, inBasket := basket.UniquePostIDsMap[id]; inBasket {
					continue
				}
				if _, queued := toCheckSet[id]; !queued {
					toCheckSet[id] = struct{}{}
					toCheck = append(toCheck, id)
				}
			}
		}
	}
	basket.mutex.RUnlock()

	if isFull || len(toCheck) == 0 {
		return 0
	}

	seenMap := cachedHasSeenBatch(ctx, userID, toCheck)

	// 5. Remplissage du panier en respectant les quotas par tag et les contextes de republication VIP
	totalAdded := 0
	nowMs := domain.NowMillis()
	for _, plan := range plans {
		if totalAdded >= remainingTarget {
			break
		}
		addedForTag := 0
		for _, k := range plan.keys {
			if totalAdded >= remainingTarget || addedForTag >= plan.target {
				break
			}
			for _, pid := range parsedByKey[k] {
				if totalAdded >= remainingTarget || addedForTag >= plan.target {
					break
				}
				if seenMap != nil && seenMap[pid] {
					continue
				}
				if basket.addWithoutSeenCheck(pid, originTag) {
					addedForTag++
					totalAdded++
					if plan.vipActorID > 0 {
						basket.mergeRepostContext(pid, 0, plan.vipActorID, nowMs)
					}
				}
			}
		}
	}

	return totalAdded
}

// fetchTagCandidatesForLang pioche dans TrendTagDaily (aujourd'hui/hier) puis TrendTagWeekly puis TagPosts de la langue cible.
func fetchTagCandidatesForLang(ctx context.Context, userID int64, basket *candidateBasket, lang int, tag, dateStr, yesterdayStr, weekStr string, target int) int {
	if target <= 0 {
		return 0
	}
	added := 0

	if redis.TrendTagDaily != nil {
		dailyTagKey := redis.TrendTagDaily.Key(variables.TrendTagDailySubKey(lang, tag, dateStr))
		added += basket.fetchDeterministicallyFromZSET(ctx, userID, dailyTagKey, target-added, originTag)
		if added < target && yesterdayStr != "" {
			yTagKey := redis.TrendTagDaily.Key(variables.TrendTagDailySubKey(lang, tag, yesterdayStr))
			added += basket.fetchDeterministicallyFromZSET(ctx, userID, yTagKey, target-added, originTag)
		}
	}

	// Fallback Cold-Start 1 : Rayon Hebdomadaire (Weekly) de la même langue
	if added < target && redis.TrendTagWeekly != nil {
		weeklyTagKey := redis.TrendTagWeekly.Key(variables.TrendTagWeeklySubKey(lang, tag, weekStr))
		added += basket.fetchDeterministicallyFromZSET(ctx, userID, weeklyTagKey, target-added, originTag)
	}

	// Fallback Cold-Start 2 : Index chronologique du tag dans la même langue
	if added < target && redis.TagPosts != nil {
		idxTagKey := redis.TagPosts.Key(variables.TagIndexSubKey(lang, tag))
		added += basket.fetchDeterministicallyFromZSET(ctx, userID, idxTagKey, target-added, originTag)
	}

	// Fallback compatibilité ascendante (clés sans préfixe langue / legacy)
	if added < target && lang == variables.DefaultContentLanguage {
		if redis.TrendTagDaily != nil {
			added += basket.fetchDeterministicallyFromZSET(ctx, userID, redis.TrendTagDaily.Key(fmt.Sprintf("%s:%s", tag, dateStr)), target-added, originTag)
		}
		if added < target {
			legacyTagKey := fmt.Sprintf(variables.RedisKeyTrendTagDaily, tag, dateStr)
			added += basket.fetchDeterministicallyFromZSET(ctx, userID, legacyTagKey, target-added, originTag)
		}
	}
	return added
}

// fetchRecentFallbackForLang pioche dans RankedPosts strict:recent:{lang} lors d'un Cold-Start.
func fetchRecentFallbackForLang(ctx context.Context, userID int64, basket *candidateBasket, lang int, target int) int {
	if target <= 0 || redis.RankedPosts == nil {
		return 0
	}
	recentKey := redis.RankedPosts.Key(variables.StrictRankSubKey(variables.StrictTypeRecent, lang))
	return basket.fetchDeterministicallyFromZSET(ctx, userID, recentKey, target, originGlobal)
}
