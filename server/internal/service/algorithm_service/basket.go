package algorithm_service

import (
	"context"
	"math"
	"math/rand"
	"strconv"
	"strings"
	"sync"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/repost_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_error"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/numan_log"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// ############################################################################
// # SECTION 1 : CONFIGURATION DES QUOTAS ET ORIGINES
// ############################################################################

// candidateOrigin définit la provenance d'un post dans le panier pour l'A/B testing et les métriques.
type candidateOrigin string

const (
	originSocial candidateOrigin = "SOCIAL" // Issu des abonnements ou amis
	originTag    candidateOrigin = "TAG"    // Issu des préférences thématiques de l'utilisateur
	originGlobal candidateOrigin = "GLOBAL" // Issu des tendances pures (Sérendipité / Découverte)
)

// Quotas définit les règles de répartition et la taille cible du panier de candidats bruts.
type Quotas struct {
	MaxCandidates int     // Taille cible totale du panier (ex: 1000)
	SocialRatio   float64 // Proportion de posts issus du réseau d'abonnements/amis (ex: 0.3)
	TagRatio      float64 // Proportion de posts issus des affinités thématiques (ex: 0.5)
	GlobalRatio   float64 // Proportion de posts issus des tendances globales (ex: 0.2)
}

// validate s'assure de l'exactitude mathématique et de la cohérence des quotas injectés.
func (quotas *Quotas) validate() error {
	if quotas.MaxCandidates <= 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Le nombre maximum de candidats doit être strictement positif.", nil)
	}

	// Tolérance aux imprécisions microscopiques d'arrondi des float
	sumOfRatios := quotas.SocialRatio + quotas.TagRatio + quotas.GlobalRatio
	if math.Abs(sumOfRatios-1.0) > 1e-6 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "La somme des ratios de distribution doit être strictement égale à 1.0.", nil)
	}

	if quotas.SocialRatio < 0 || quotas.TagRatio < 0 || quotas.GlobalRatio < 0 {
		return numan_error.NewBadRequest(numan_error.CodeInvalidPayload, "Les ratios de distribution ne peuvent pas être négatifs.", nil)
	}

	return nil
}

// getQuotaSizes convertit les ratios en tailles absolues d'IDs à collecter.
// Sécurise le calcul pour éviter toute perte ou surplus d'unité lié aux arrondis de flottants.
func (quotas *Quotas) getQuotaSizes() (socialSize, tagSize, globalSize int) {
	socialSize = int(math.Round(float64(quotas.MaxCandidates) * quotas.SocialRatio))
	tagSize = int(math.Round(float64(quotas.MaxCandidates) * quotas.TagRatio))

	// Le dernier segment prend le reste exact pour garantir la stricte égalité avec MaxCandidates
	globalSize = quotas.MaxCandidates - (socialSize + tagSize)
	return socialSize, tagSize, globalSize
}

// ############################################################################
// # SECTION 2 : LE PANIER DE CANDIDATS (BASKET)
// ############################################################################

// basketItem représente un post dans le panier avant son passage en "caisse" (MMR).
type basketItem struct {
	PostID int64
	Origin candidateOrigin
}

// basketPersonality est l'ADN du feed, dicté exclusivement par sa Seed
type basketPersonality struct {
	TagVariance         float64 // Modifie le quota global vs tags (Ex: ±15%)
	ExplorationExponent float64 // Si < 1 : Aventureux (lisse les poids). Si > 1 : Conservateur (accentue le top)
	RankSkew            float64 // Plus c'est élevé, plus l'aléatoire favorise les index proches de 0 (le Top)
	FreshnessBias       float64 // 0.0 à 1.0. Détermine la probabilité de piocher dans le Hourly plutôt que le Daily
}

// candidateBasket représente UN seul panier avec son ADN
type candidateBasket struct {
	mutex            sync.RWMutex
	UniquePostIDsMap map[int64]struct{} // Set pour dédoublonnage en O(1)
	Items            []basketItem
	RepostContexts   map[int64]*repost_models.RepostContext // Attribution agrégée par post_id
	Capacity         int
	IsFull           bool

	Seed        int64
	RandomGen   *rand.Rand
	Personality basketPersonality
}

// newCandidateBasket initialise un panier et forge sa personnalité de manière déterministe
func newCandidateBasket(capacity int, seed int64) *candidateBasket {
	randomGen := rand.New(rand.NewSource(seed))

	personality := basketPersonality{
		// Variance de -15% à +15% sur les quotas
		TagVariance: (randomGen.Float64() * 0.30) - 0.15,
		// Exposant de 0.5 (très explorateur) à 2.0 (très conservateur)
		ExplorationExponent: (randomGen.Float64() * 1.5) + 0.5,
		// Puissance de courbure de 1.5 à 4.0. (4.0 = On tire presque toujours les premiers)
		RankSkew: (randomGen.Float64() * 2.5) + 1.5,
		// Biais de fraîcheur (0 = Aime les vieux posts certifiés, 1 = Aime les posts de l'heure)
		FreshnessBias: randomGen.Float64(),
	}

	return &candidateBasket{
		UniquePostIDsMap: make(map[int64]struct{}, capacity),
		Items:            make([]basketItem, 0, capacity),
		RepostContexts:   make(map[int64]*repost_models.RepostContext),
		Capacity:         capacity,
		IsFull:           false,
		Seed:             seed,
		RandomGen:        randomGen,
		Personality:      personality,
	}
}

// mergeRepostContext agrège l'attribution multi-acteurs d'une republication sur le post_id original.
func (basket *candidateBasket) mergeRepostContext(postID, repostID, actorID, repostedAt int64) {
	if basket == nil || postID <= 0 || actorID <= 0 {
		return
	}
	basket.mutex.Lock()
	defer basket.mutex.Unlock()
	if basket.RepostContexts == nil {
		basket.RepostContexts = make(map[int64]*repost_models.RepostContext)
	}
	existing, exists := basket.RepostContexts[postID]
	if !exists || existing == nil {
		basket.RepostContexts[postID] = &repost_models.RepostContext{
			RepostID:          repostID,
			RepostedByUserIDs: []int64{actorID},
			RepostedAt:        repostedAt,
		}
		return
	}
	alreadyListed := false
	for _, uid := range existing.RepostedByUserIDs {
		if uid == actorID {
			alreadyListed = true
			break
		}
	}
	if !alreadyListed {
		existing.RepostedByUserIDs = append(existing.RepostedByUserIDs, actorID)
	}
	if repostedAt > existing.RepostedAt {
		existing.RepostedAt = repostedAt
		if repostID > 0 {
			existing.RepostID = repostID
		}
	} else if existing.RepostID == 0 && repostID > 0 {
		existing.RepostID = repostID
	}
}

// snapshotRepostContexts retourne une copie valeur de la map des contextes de republication.
func (basket *candidateBasket) snapshotRepostContexts() map[int64]repost_models.RepostContext {
	if basket == nil {
		return nil
	}
	basket.mutex.RLock()
	defer basket.mutex.RUnlock()
	if len(basket.RepostContexts) == 0 {
		return nil
	}
	out := make(map[int64]repost_models.RepostContext, len(basket.RepostContexts))
	for pid, rc := range basket.RepostContexts {
		if rc == nil {
			continue
		}
		actors := make([]int64, len(rc.RepostedByUserIDs))
		copy(actors, rc.RepostedByUserIDs)
		out[pid] = repost_models.RepostContext{
			RepostID:          rc.RepostID,
			RepostedByUserIDs: actors,
			RepostedAt:        rc.RepostedAt,
		}
	}
	return out
}

// Add tente d'insérer un post dans le panier (Dédoublonnage O(1) + Cuckoo Filter)
func (basket *candidateBasket) Add(ctx context.Context, userID int64, postID int64, origin candidateOrigin) bool {
	basket.mutex.Lock()
	defer basket.mutex.Unlock()

	if basket.IsFull {
		return false
	}

	if _, exists := basket.UniquePostIDsMap[postID]; !exists {
		// VÉRIFICATION CUCKOO FILTER (L'utilisateur l'a-t-il déjà vu ?)
		if service.HasSeen(ctx, userID, postID) {
			return false
		}

		basket.Items = append(basket.Items, basketItem{PostID: postID, Origin: origin})
		basket.UniquePostIDsMap[postID] = struct{}{}

		if len(basket.Items) >= basket.Capacity {
			basket.IsFull = true
		}
		return true
	}
	return false
}

// addWithoutSeenCheck insère un post dans le panier sans relancer le Cuckoo Filter
// (utilisé lorsque la vérification HasSeen a déjà été effectuée en amont pour un lot A/B/C).
func (basket *candidateBasket) addWithoutSeenCheck(postID int64, origin candidateOrigin) bool {
	basket.mutex.Lock()
	defer basket.mutex.Unlock()

	if basket.IsFull {
		return false
	}
	if _, exists := basket.UniquePostIDsMap[postID]; exists {
		return false
	}

	basket.Items = append(basket.Items, basketItem{PostID: postID, Origin: origin})
	basket.UniquePostIDsMap[postID] = struct{}{}
	if len(basket.Items) >= basket.Capacity {
		basket.IsFull = true
	}
	return true
}

// size retourne la taille actuelle du panier de manière thread-safe
func (basket *candidateBasket) size() int {
	basket.mutex.RLock()
	defer basket.mutex.RUnlock()
	return len(basket.Items)
}

// fetchDeterministicallyFromZSET utilise la personnalité du panier (Seed + Skew) pour extraire
// des posts de manière pseudo-aléatoire mais 100% déterministe, favorisant le haut du classement.
func (basket *candidateBasket) fetchDeterministicallyFromZSET(ctx context.Context, userID int64, zsetKey string, targetCount int, origin candidateOrigin) int {
	if targetCount <= 0 {
		return 0
	}

	// 1. Déterminer la taille totale disponible dans le rayon (ZSET)
	totalElements, err := redis.ZCard(ctx, zsetKey)
	if err != nil || totalElements == 0 {
		return 0
	}

	// 2. Génération des Ranks avec l'ADN du panier
	// On demande +50% au pipeline pour compenser les doublons potentiels (déjà en panier ou vus)
	fetchBatchSize := int(float64(targetCount) * 1.5)
	if fetchBatchSize > int(totalElements) {
		fetchBatchSize = int(totalElements)
	}

	successfullyAddedCount := 0
	attemptedRanksMap := make(map[int64]struct{})
	maxSafetyAttempts := int(totalElements) * 3

	// Boucle de compensation : on pioche tant qu'il nous manque des posts et qu'on n'a pas épuisé le ZSET
	for successfullyAddedCount < targetCount && len(attemptedRanksMap) < int(totalElements) && maxSafetyAttempts > 0 {
		currentBatchSize := targetCount - successfullyAddedCount
		ranksToFetch := make([]int64, 0, currentBatchSize)

		for len(ranksToFetch) < currentBatchSize && len(attemptedRanksMap) < int(totalElements) {
			maxSafetyAttempts--

			// MAGIE MATHÉMATIQUE : Courbure de la probabilité via le RankSkew
			normalizedRandomValue := math.Pow(basket.RandomGen.Float64(), basket.Personality.RankSkew)
			rank := int64(normalizedRandomValue * float64(totalElements))
			if rank >= totalElements {
				rank = totalElements - 1
			}

			if _, alreadyAttempted := attemptedRanksMap[rank]; !alreadyAttempted {
				attemptedRanksMap[rank] = struct{}{}
				ranksToFetch = append(ranksToFetch, rank)
			}
		}

		if len(ranksToFetch) == 0 {
			break // Le ZSET est totalement épuisé
		}

		// 3. Extraction Chirurgicale via Pipeline abstrait
		results, err := redis.ZRevRangeByRanks(ctx, zsetKey, ranksToFetch) // 4. Dépouillement et ajout au panier
		if err != nil {
			numan_log.Warn(ctx).Err(err).Dep(numan_log.DepRedis).Str("zset_key", zsetKey).Msg("feed_zset_extract_failed")
			break
		}
		parsedIDs := pkg.ParseInt64List(results)
		if len(parsedIDs) == 0 {
			continue
		}

		// Filtrage local O(1) des doublons déjà présents dans le panier avant l'appel batch Cuckoo
		candidatesToCheck := make([]int64, 0, len(parsedIDs))
		basket.mutex.RLock()
		isFull := basket.IsFull
		if !isFull {
			for _, id := range parsedIDs {
				if _, exists := basket.UniquePostIDsMap[id]; !exists {
					candidatesToCheck = append(candidatesToCheck, id)
				}
			}
		}
		basket.mutex.RUnlock()
		if isFull || len(candidatesToCheck) == 0 {
			if isFull {
				break
			}
			continue
		}

		// 1 seul RTT pipeline Redis (CF.MEXISTS) pour tout le lot au lieu de N appels séquentiels
		seenMap := service.HasSeenBatch(ctx, userID, candidatesToCheck)
		for _, parsedID := range candidatesToCheck {
			if seenMap != nil && seenMap[parsedID] {
				continue
			}
			if basket.addWithoutSeenCheck(parsedID, origin) {
				successfullyAddedCount++
			}
		}
	}

	return successfullyAddedCount
}

// ############################################################################
// # SECTION 3 : LE CHARIOT (Gestionnaire des Feeds Parallèles)
// ############################################################################

// feedBaskets orchestre la création simultanée des Feeds A, B et C
type feedBaskets struct {
	FeedA *candidateBasket
	FeedB *candidateBasket
	FeedC *candidateBasket
}

// newFeedBaskets crée le chariot avec les 3 graines générées pour la session
func newFeedBaskets(capacity int, seedA, seedB, seedC int64) *feedBaskets {
	return &feedBaskets{
		FeedA: newCandidateBasket(capacity, seedA),
		FeedB: newCandidateBasket(capacity, seedB),
		FeedC: newCandidateBasket(capacity, seedC),
	}
}

// parseMailboxMemberFull décode un membre de FeedsMailbox avec métadonnées de republication optionnelles.
// Supporte les formats "{postID}:r:{repostID}:{actorID}", "{postID}:{authorID}" et legacy "{postID}".
func parseMailboxMemberFull(raw string) (postID int64, actorID int64, repostID int64, isRepost bool, ok bool) {
	if raw == "" {
		return 0, 0, 0, false, false
	}
	parts := strings.Split(raw, ":")
	if len(parts) == 4 && parts[1] == "r" {
		pid, errPost := strconv.ParseInt(parts[0], 10, 64)
		rid, errRep := strconv.ParseInt(parts[2], 10, 64)
		aid, errActor := strconv.ParseInt(parts[3], 10, 64)
		if errPost != nil || pid <= 0 || errRep != nil || rid <= 0 || errActor != nil || aid <= 0 {
			return 0, 0, 0, false, false
		}
		return pid, aid, rid, true, true
	}
	if len(parts) == 2 {
		pid, errPost := strconv.ParseInt(parts[0], 10, 64)
		if errPost != nil || pid <= 0 {
			return 0, 0, 0, false, false
		}
		aid, errAuthor := strconv.ParseInt(parts[1], 10, 64)
		if errAuthor != nil || aid < 0 {
			aid = 0
		}
		return pid, aid, 0, false, true
	}
	if len(parts) == 1 {
		pid, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || pid <= 0 {
			return 0, 0, 0, false, false
		}
		return pid, 0, 0, false, true
	}
	return 0, 0, 0, false, false
}

// loadSocialMailbox lit le ZSET préparé par le Worker asynchrone et injecte les posts sociaux
// dans les 3 paniers en respectant le quota social global (SocialRatio) et le plafond par auteur.
func (feedBaskets *feedBaskets) loadSocialMailbox(ctx context.Context, userID int64, socialQuota int) (int, error) {
	return loadSocialMailboxIntoBaskets(ctx, userID, socialQuota, feedBaskets.FeedA, feedBaskets.FeedB, feedBaskets.FeedC)
}

// loadSocialMailboxIntoBaskets lit la Mailbox du plus récent au plus ancien, plafonne le nombre total
// de candidats injectés (socialQuota) ainsi que le nombre de posts par auteur (MailboxMaxPostsPerAuthor),
// puis supprime sélectivement (ZREM) les posts consommés, déjà vus ou excédentaires d'un même auteur.
func loadSocialMailboxIntoBaskets(ctx context.Context, userID int64, socialQuota int, targets ...*candidateBasket) (int, error) {
	if socialQuota <= 0 || len(targets) == 0 {
		return 0, nil
	}

	zMembers, err := redis.FeedsMailbox.ZRevRangeWithScores(ctx, userID, 0, -1)
	if err != nil {
		return 0, err
	}
	if len(zMembers) == 0 {
		return 0, nil
	}

	maxPerAuthor := variables.MailboxMaxPostsPerAuthor
	authorCounts := make(map[int64]int)
	seenInBatch := make(map[int64]struct{}, socialQuota)
	membersToRemove := make([]any, 0, len(zMembers))
	addedCount := 0

	for _, zEntry := range zMembers {
		rawMember, okStr := zEntry.Member.(string)
		if !okStr {
			continue
		}
		repostedAt := int64(zEntry.Score)
		postID, authorID, repostID, isRepost, ok := parseMailboxMemberFull(rawMember)
		if !ok {
			membersToRemove = append(membersToRemove, rawMember)
			continue
		}

		// Dédoublonnage strict sur post_id + agrégation multi-acteurs des republications (B1, B2, ...)
		if _, dup := seenInBatch[postID]; dup {
			if isRepost && authorID > 0 {
				for _, target := range targets {
					if target != nil {
						target.mergeRepostContext(postID, repostID, authorID, repostedAt)
					}
				}
			}
			membersToRemove = append(membersToRemove, rawMember)
			continue
		}

		// Plafond par auteur : si l'auteur a déjà atteint MailboxMaxPostsPerAuthor dans ce panier,
		// on écarte ET on supprime ses publications plus anciennes de la mailbox pour éviter
		// qu'elles ne reviennent saturer les scrolls suivants.
		if maxPerAuthor > 0 && authorID > 0 && authorCounts[authorID] >= maxPerAuthor {
			membersToRemove = append(membersToRemove, rawMember)
			continue
		}

		// Plafond global de la Mailbox dans le panier (SocialRatio) :
		// une fois le quota atteint, les posts d'autres auteurs restent dans la mailbox
		// pour les générations/extensions suivantes (bornés par FanOutRetentionLimit et StandardTTL).
		if addedCount >= socialQuota {
			continue
		}

		// Vérification Cuckoo Filter : un post déjà vu est purgé de la mailbox sans consommer de quota.
		if service.HasSeen(ctx, userID, postID) {
			membersToRemove = append(membersToRemove, rawMember)
			continue
		}

		insertedAny := false
		for _, target := range targets {
			if target != nil && target.addWithoutSeenCheck(postID, originSocial) {
				insertedAny = true
				if isRepost && authorID > 0 {
					target.mergeRepostContext(postID, repostID, authorID, repostedAt)
				}
			}
		}

		if insertedAny {
			seenInBatch[postID] = struct{}{}
			if authorID > 0 {
				authorCounts[authorID]++
			}
			addedCount++
			membersToRemove = append(membersToRemove, rawMember)
		}
	}

	// Suppression sélective (ZREM) : sans race condition avec un Fan-Out concurrent
	// et sans perte des posts non consommés d'autres amis au-delà du quota social.
	if len(membersToRemove) > 0 {
		if errRem := redis.FeedsMailbox.ZRem(ctx, userID, membersToRemove...); errRem != nil {
			numan_log.Error(ctx).Err(errRem).Dep(numan_log.DepRedis).Count(len(membersToRemove)).Msg("social_mailbox_trim_failed")
			return addedCount, numan_error.NewInternal(errRem)
		}
	}

	return addedCount, nil
}
