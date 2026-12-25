package algorithm_service

import (
	"math"
	"math/rand"
	"sync"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
)

// postCandidate représente un post candidat dans le pipeline de feed personnalisé.
type postCandidate struct {
	PostID        int64
	AuthorID      int64
	TrendScore    float64   // S(p,t) — Le score de tendance global issu du ZSET Redis
	ContentVec    []float32 // ĉ_p ∈ R^224 — Le vecteur de contenu normalisé
	PriorityLevel int       // Niveau de priorité (0=Normal, 1=Certifié, 2=Admin, etc.)
	PersonalScore float64   // R(u,p) — Le score d'affinité final calculé pour CET utilisateur
	MatrixIdx     int       // Position (index) du post dans la matrice de similarité G
	IsSerendipity bool      // Détermine si le post a été injecté par le mécanisme de sérendipité
}

// simMatrixState représente l'état en mémoire de la matrice de similarité croisée.
type simMatrixState struct {
	FlattenedMatrix []float32 // Matrice aplatie [n×n] où Index = i*n + j
	DimensionSize   int       // La taille 'n' de la matrice
	PostIDs         []int64   // Liste ordonnée des IDs de posts correspondant à la matrice
	ExpiresAt       time.Time // Timestamp d'expiration du cache (habituellement 5 minutes)
}

var (
	simCacheMu sync.RWMutex
	simCache   *simMatrixState
)

// ############################################################################
// # ÉTAPE 1 : OPÉRATIONS VECTORIELLES FONDAMENTALES (SIMD FRIENDLY)
// ############################################################################

// dotProductN calcule le produit scalaire (Dot Product) de deux vecteurs.
// Déroulé x8 avec élimination des bounds-checks (BCE) et accumulateurs indépendants
// pour maximiser le débit FMA/SIMD sans perte de précision.
func dotProductN(vectorA, vectorB []float32) float32 {
	n := len(vectorA)
	if n == 0 || n != len(vectorB) {
		return 0.0 // Sécurité : on évite un panic (Out of Bounds) si les vecteurs diffèrent
	}
	_ = vectorA[n-1]
	_ = vectorB[n-1]

	var s0, s1, s2, s3, s4, s5, s6, s7 float32
	i := 0
	for ; i+7 < n; i += 8 {
		a := vectorA[i : i+8 : i+8]
		b := vectorB[i : i+8 : i+8]
		s0 += a[0] * b[0]
		s1 += a[1] * b[1]
		s2 += a[2] * b[2]
		s3 += a[3] * b[3]
		s4 += a[4] * b[4]
		s5 += a[5] * b[5]
		s6 += a[6] * b[6]
		s7 += a[7] * b[7]
	}
	for ; i < n; i++ {
		s0 += vectorA[i] * vectorB[i]
	}

	return ((s0 + s1) + (s2 + s3)) + ((s4 + s5) + (s6 + s7))
}

// ############################################################################
// # ÉTAPE 2 : CALCUL DES SCORES D'AFFINITÉ ET DE CORRÉLATION
// ############################################################################

// computeSocialAffinity calcule le score d'affinité sociale A(u,p).
// Il extrait uniquement le "bloc social" des vecteurs (les 64 dernières dimensions)
// et normalise le résultat du cosinus entre 0 et 1.
func computeSocialAffinity(userVec, contentVec []float32) float64 {
	if len(userVec) < variables.VectorDimTotal || len(contentVec) < variables.VectorDimTotal {
		return 0.5 // Valeur neutre si les vecteurs sont incomplets ou corrompus
	}

	// 1. Extraction des sous-blocs sociaux grâce aux variables globales
	startIndex := variables.VectorOffSoc
	endIndex := variables.VectorOffSoc + variables.VectorDimSoc

	userSocialBlock := userVec[startIndex:endIndex]
	contentSocialBlock := contentVec[startIndex:endIndex]

	// 2. Produit scalaire sur le sous-espace social (Donne une valeur entre -1 et 1)
	dot := dotProductN(userSocialBlock, contentSocialBlock)

	// 3. Normalisation Mathématique : On translate de [-1, 1] vers [0, 1]
	normalizedAffinity := (float64(dot) + 1.0) / 2.0
	return normalizedAffinity
}

// computePearsonEngagement calcule la corrélation de Pearson sur le bloc d'engagement.
// Mesure la cohérence comportementale entre ce que l'utilisateur fait, et ce que le post génère.
func computePearsonEngagement(userEngBlock, contentEngBlock []float32) float64 {
	const dimension = variables.VectorDimEng // Par défaut = 8

	// 1. Calcul des moyennes des deux blocs
	var meanUser, meanContent float64
	for i := 0; i < dimension; i++ {
		meanUser += float64(userEngBlock[i])
		meanContent += float64(contentEngBlock[i])
	}
	meanUser /= float64(dimension)
	meanContent /= float64(dimension)

	// 2. Calcul des écarts (Covariance) et des variances au carré
	var sumCovariance, sumUserVarianceSq, sumContentVarianceSq float64
	for i := 0; i < dimension; i++ {
		deltaUser := float64(userEngBlock[i]) - meanUser
		deltaContent := float64(contentEngBlock[i]) - meanContent

		sumCovariance += deltaUser * deltaContent
		sumUserVarianceSq += deltaUser * deltaUser
		sumContentVarianceSq += deltaContent * deltaContent
	}

	// 3. Dénominateur : Racine de la multiplication des variances
	denominator := math.Sqrt(sumUserVarianceSq * sumContentVarianceSq)

	// Sécurité anti-division par zéro (Si l'un des vecteurs est plat/constant)
	if denominator < 1e-10 {
		return 0.0 // Corrélation indéfinie = neutre
	}

	return sumCovariance / denominator
}

// computePersonalizedScore assemble toutes les métriques pour fournir le score R(u,p).
// C'est le score final qui décidera si le post mérite d'apparaître pour cet utilisateur.
func computePersonalizedScore(
	trendScore float64,
	userVec, contentVec []float32,
	authorID int64,
	friendIDs map[int64]bool,
	priorityLevel int,
) float64 {
	// Multiplicateur de priorité borné [1.0, 2.0].
	// Si trendScore != 1.0, le score issu du MOST Cache intègre déjà le multiplicateur de priorité :
	// on ne l'applique donc une seconde fois que si trendScore == 1.0 (ex: post social hors ZSET de tendance).
	clampedPriority := priorityLevel
	if clampedPriority < 0 {
		clampedPriority = 0
	} else if clampedPriority > 4 {
		clampedPriority = 4
	}
	priorityMultiplier := 1.0
	if trendScore == 1.0 && clampedPriority > 0 {
		priorityMultiplier = 1.0 + (float64(clampedPriority) * 0.25)
	}

	// Si les vecteurs sont invalides, on fallback sur le score global
	if len(userVec) != variables.VectorDimTotal || len(contentVec) != variables.VectorDimTotal {
		return trendScore * priorityMultiplier
	}

	// ÉTAPE A : Similarité Cosinus Globale (Produit scalaire complet)
	cosineSimilarity := float64(dotProductN(userVec, contentVec))

	// ÉTAPE B : Affinité Sociale pure (A(u,p))
	socialAffinity := computeSocialAffinity(userVec, contentVec)

	// ÉTAPE C : Indicateur d'amitié directe (B(u,p))
	var friendBoost = 0.0
	if friendIDs != nil && friendIDs[authorID] {
		friendBoost = 1.0
	}

	// ÉTAPE D : Cohérence comportementale (Pearson sur le bloc engagement)
	startIndex := variables.VectorOffEng
	endIndex := variables.VectorOffEng + variables.VectorDimEng
	pearsonCorrelation := computePearsonEngagement(userVec[startIndex:endIndex], contentVec[startIndex:endIndex])

	// ÉTAPE E : Formule Composite (La recette secrète numan)
	// Compression logarithmique de S(p,t) pour empêcher un mega-viral hors-sujet d'écraser
	// un contenu hautement pertinent, combinée à un contraste quadratique signé sur le cosinus.
	signedCosineContrast := cosineSimilarity * math.Abs(cosineSimilarity)
	innerFormula := (variables.TDDRho * signedCosineContrast) +
		((1.0 - variables.TDDRho) * socialAffinity) +
		(variables.TDDEta * friendBoost) +
		(variables.TDDEtaP * pearsonCorrelation)

	compressedTrend := math.Log1p(math.Max(0.0, trendScore))
	baseScore := compressedTrend * innerFormula

	return baseScore * priorityMultiplier
}

// ############################################################################
// # ÉTAPE 3 : MATRICE DE SIMILARITÉ ET CACHE EN MÉMOIRE
// ############################################################################

// buildSimilarityMatrix construit la matrice de similarité croisée G.
// G_{i,j} = Similarité entre le post_service I et le post_service J.
// Elle est stockée sous forme de tableau plat (row-major) pour la performance CPU.
func buildSimilarityMatrix(candidates []postCandidate) ([]float32, int) {
	dimensionSize := len(candidates)
	if dimensionSize == 0 {
		return nil, 0
	}

	// Allocation de la matrice aplatie
	flattenedMatrix := make([]float32, dimensionSize*dimensionSize)

	for i := 0; i < dimensionSize; i++ {
		// La similarité d'un post avec lui-même est toujours 1.0 (Vecteurs normalisés L2)
		flattenedMatrix[i*dimensionSize+i] = 1.0

		vectorI := candidates[i].ContentVec
		if len(vectorI) != variables.VectorDimTotal {
			continue
		}

		// Optimisation mathématique : la matrice est symétrique (G[i,j] == G[j,i]).
		// On ne calcule que le triangle supérieur.
		for j := i + 1; j < dimensionSize; j++ {
			vectorJ := candidates[j].ContentVec
			if len(vectorJ) != variables.VectorDimTotal {
				continue
			}

			dot := dotProductN(vectorI, vectorJ)
			flattenedMatrix[i*dimensionSize+j] = dot
			flattenedMatrix[j*dimensionSize+i] = dot
		}
	}

	return flattenedMatrix, dimensionSize
}

// getOrBuildSimMatrix retourne la matrice depuis la RAM, ou la calcule si le cache a expiré.
func getOrBuildSimMatrix(candidates []postCandidate) ([]float32, int) {
	now := domain.NowTime()

	// 1. Lecture Rapide (RLock)
	simCacheMu.RLock()
	isCacheValid := simCache != nil && now.Before(simCache.ExpiresAt)

	if isCacheValid && candidatesMatch(simCache.PostIDs, candidates) {
		matrix, size := simCache.FlattenedMatrix, simCache.DimensionSize
		simCacheMu.RUnlock()
		return matrix, size
	}
	simCacheMu.RUnlock()

	// 2. Reconstruction car le cache est invalide ou les candidats ont changé
	newMatrix, newSize := buildSimilarityMatrix(candidates)

	extractedPostIDs := make([]int64, len(candidates))
	for i, candidate := range candidates {
		extractedPostIDs[i] = candidate.PostID
	}

	// 3. Écriture Sécurisée (Lock exclusif avec Double-Check Pattern)
	simCacheMu.Lock()
	defer simCacheMu.Unlock()

	isCacheValidAfterLock := simCache != nil && now.Before(simCache.ExpiresAt)
	if isCacheValidAfterLock && candidatesMatch(simCache.PostIDs, candidates) {
		return simCache.FlattenedMatrix, simCache.DimensionSize
	}

	simCache = &simMatrixState{
		FlattenedMatrix: newMatrix,
		DimensionSize:   newSize,
		PostIDs:         extractedPostIDs,
		ExpiresAt:       now.Add(5 * time.Minute), // Renouvellement de la fenêtre de 5 min
	}

	return newMatrix, newSize
}

// candidatesMatch vérifie en O(n) si la liste stockée en cache correspond aux candidats actuels.
func candidatesMatch(cachedIDs []int64, candidates []postCandidate) bool {
	if len(cachedIDs) != len(candidates) {
		return false
	}
	for i, candidate := range candidates {
		if cachedIDs[i] != candidate.PostID {
			return false
		}
	}
	return true
}

// ############################################################################
// # ÉTAPE 4 : MOTEUR DE DIVERSITÉ MMR (Maximal Marginal Relevance)
// ############################################################################

// runMMR sélectionne les posts en équilibrant deux forces :
// 1. Pertinence (Le post est-il parfait pour l'utilisateur ?)
// 2. Redondance (L'utilisateur vient-il de voir 5 posts identiques juste avant ?)
func runMMR(candidates []postCandidate, similarityMatrix []float32, matrixDimension int, lambdaDiversity float64, requestedLimit int) []postCandidate {
	totalCandidates := len(candidates)
	if totalCandidates == 0 || requestedLimit <= 0 {
		return nil
	}

	if requestedLimit > totalCandidates {
		requestedLimit = totalCandidates
	}

	selectedCandidates := make([]postCandidate, 0, requestedLimit)
	selectedMatrixIndexes := make([]int, 0, requestedLimit)
	selectedAuthorCounts := make(map[int64]int)
	maxPerAuthor := variables.FeedMaxPostsPerAuthor

	isAvailable := make([]bool, totalCandidates)
	for i := range isAvailable {
		isAvailable[i] = true
	}

	pickBest := func(enforceAuthorCap bool) int {
		var bestMarginalScore = math.Inf(-1)
		bestIdx := -1

		// Évaluation marginale de tous les candidats restants
		for i := range candidates {
			if !isAvailable[i] {
				continue
			}

			// Garde-fou final de diversité par auteur dans le lot généré
			if enforceAuthorCap && maxPerAuthor > 0 && candidates[i].AuthorID > 0 && selectedAuthorCounts[candidates[i].AuthorID] >= maxPerAuthor {
				continue
			}

			// Force A : La pertinence (pondérée par Lambda)
			relevanceScore := lambdaDiversity * candidates[i].PersonalScore
			marginalScore := relevanceScore

			// Force B : La pénalité de redondance
			// Si on a déjà sélectionné des posts, on vérifie à quel point ce candidat
			// ressemble au pire de ce qu'on a déjà pris.
			if len(selectedMatrixIndexes) > 0 {
				var maxSimilarityWithSelected = 0.0
				candidateMatrixIdx := candidates[i].MatrixIdx

				for _, selectedIdx := range selectedMatrixIndexes {
					targetMatrixIdx := candidates[selectedIdx].MatrixIdx

					// Extraction dans la matrice plate : G[ligne * taille + colonne]
					if candidateMatrixIdx >= 0 && targetMatrixIdx >= 0 && (candidateMatrixIdx*matrixDimension+targetMatrixIdx) < len(similarityMatrix) {
						similarity := float64(similarityMatrix[candidateMatrixIdx*matrixDimension+targetMatrixIdx])
						if similarity > maxSimilarityWithSelected {
							maxSimilarityWithSelected = similarity
						}
					}
				}

				redundancyPenalty := (1.0 - lambdaDiversity) * maxSimilarityWithSelected
				marginalScore -= redundancyPenalty
			}

			// Retenir le candidat ayant le meilleur score net (Pertinence - Redondance)
			if marginalScore > bestMarginalScore {
				bestMarginalScore = marginalScore
				bestIdx = i
			}
		}

		return bestIdx
	}

	// Boucle principale : on tire les posts 1 par 1 jusqu'à atteindre la limite demandée
	for len(selectedCandidates) < requestedLimit {
		bestCandidateIndex := pickBest(true)
		if bestCandidateIndex < 0 {
			// Repli souple (Cold-Start) : si le pool restant ne contient plus que des auteurs
			// déjà au plafond, on relâche la contrainte plutôt que de renvoyer un feed tronqué.
			bestCandidateIndex = pickBest(false)
		}

		// Rupture si on n'a plus rien à évaluer
		if bestCandidateIndex < 0 {
			break
		}

		// Validation et verrouillage du candidat élu
		selectedCandidates = append(selectedCandidates, candidates[bestCandidateIndex])
		selectedMatrixIndexes = append(selectedMatrixIndexes, bestCandidateIndex)
		if candidates[bestCandidateIndex].AuthorID > 0 {
			selectedAuthorCounts[candidates[bestCandidateIndex].AuthorID]++
		}
		isAvailable[bestCandidateIndex] = false
	}

	return selectedCandidates
}

// runMMROnDemand exécute la sélection gloutonne MMR en O(K·n·N) sans jamais allouer ni construire
// la matrice complète n×n G : on maintient incrémentalement maxSimWithSelected[i] en ne calculant
// le produit scalaire que contre les posts réellement élus.
// Gains : ~15-20x plus rapide et 0 Mo d'allocation de matrice.
func runMMROnDemand(candidates []postCandidate, lambdaDiversity float64, requestedLimit int) []postCandidate {
	totalCandidates := len(candidates)
	if totalCandidates == 0 || requestedLimit <= 0 {
		return nil
	}
	if requestedLimit > totalCandidates {
		requestedLimit = totalCandidates
	}

	selectedCandidates := make([]postCandidate, 0, requestedLimit)
	selectedAuthorCounts := make(map[int64]int, requestedLimit)
	maxPerAuthor := variables.FeedMaxPostsPerAuthor

	isAvailable := make([]bool, totalCandidates)
	maxSim := make([]float64, totalCandidates)
	for i := range isAvailable {
		isAvailable[i] = true
	}

	pickBest := func(enforceAuthorCap bool, hasSelected bool) int {
		bestMarginalScore := math.Inf(-1)
		bestIdx := -1
		penaltyFactor := 1.0 - lambdaDiversity

		for i := range candidates {
			if !isAvailable[i] {
				continue
			}
			if enforceAuthorCap && maxPerAuthor > 0 && candidates[i].AuthorID > 0 && selectedAuthorCounts[candidates[i].AuthorID] >= maxPerAuthor {
				continue
			}

			marginalScore := lambdaDiversity * candidates[i].PersonalScore
			if hasSelected {
				marginalScore -= penaltyFactor * maxSim[i]
			}
			if marginalScore > bestMarginalScore {
				bestMarginalScore = marginalScore
				bestIdx = i
			}
		}
		return bestIdx
	}

	for len(selectedCandidates) < requestedLimit {
		hasSelected := len(selectedCandidates) > 0
		bestIdx := pickBest(true, hasSelected)
		if bestIdx < 0 {
			bestIdx = pickBest(false, hasSelected)
		}
		if bestIdx < 0 {
			break
		}

		chosen := candidates[bestIdx]
		selectedCandidates = append(selectedCandidates, chosen)
		if chosen.AuthorID > 0 {
			selectedAuthorCounts[chosen.AuthorID]++
		}
		isAvailable[bestIdx] = false

		// Mise à jour incrémentale O(n) de la similarité max contre le post nouvellement élu
		chosenVec := chosen.ContentVec
		if len(chosenVec) == variables.VectorDimTotal {
			for i := range candidates {
				if !isAvailable[i] || len(candidates[i].ContentVec) != variables.VectorDimTotal {
					continue
				}
				sim := float64(dotProductN(candidates[i].ContentVec, chosenVec))
				if sim > maxSim[i] {
					maxSim[i] = sim
				}
			}
		}
	}

	return selectedCandidates
}

// ############################################################################
// # ÉTAPE 5 : INJECTION DE SÉRENDIPITÉ (ONDE DE DOPAMINE)
// ############################################################################

// injectSerendipity remplace de manière aléatoire (mais contrôlée) certains posts
// du feed généré par MMR par des posts de découverte pour casser les chambres d'écho,
// tout en garantissant l'absence stricte de doublons dans le lot final.
func injectSerendipity(feed []postCandidate, discoveryPool []int64, rng *rand.Rand, startIndex int) []postCandidate {
	if len(discoveryPool) == 0 || rng == nil {
		return feed
	}

	usedPostIDs := make(map[int64]bool, len(feed))
	for _, candidate := range feed {
		usedPostIDs[candidate.PostID] = true
	}

	unusedPool := make([]int64, 0, len(discoveryPool))
	for _, id := range discoveryPool {
		if !usedPostIDs[id] {
			unusedPool = append(unusedPool, id)
		}
	}

	if len(unusedPool) == 0 {
		return feed
	}

	for i := range feed {
		if len(unusedPool) == 0 {
			break
		}

		// 1. L'Onde de Dopamine (DopamineWave) dicte combien de contenu "sûr"
		// l'utilisateur a besoin à cet instant précis (index).
		affinityRequired := dopamineWave(float64(startIndex + i))

		// Sur le Hook initial et les pics de Dirac (>= 0.85), on garantit un Banger MMR sans le remplacer.
		if affinityRequired >= 0.85 {
			continue
		}

		// 2. La probabilité de surprise (Sérendipité) est l'inverse exact de ce besoin.
		probabilityOfSurprise := 1.0 - affinityRequired

		// 3. Jet de dé contre la probabilité calculée
		if rng.Float64() < probabilityOfSurprise {
			randomPoolIndex := rng.Intn(len(unusedPool))
			chosenID := unusedPool[randomPoolIndex]

			// Retrait du post choisi de la réserve disponible et libération de l'ancien ID
			unusedPool[randomPoolIndex] = unusedPool[len(unusedPool)-1]
			unusedPool = unusedPool[:len(unusedPool)-1]
			usedPostIDs[chosenID] = true

			// On écrase le post du MMR par un post de découverte brut unique
			feed[i] = postCandidate{
				PostID:        chosenID,
				IsSerendipity: true,
				MatrixIdx:     -1, // Sécurité : ce post n'est pas dans la matrice calculée
			}
		}
	}

	return feed
}

// orderFeedByDopamineWave sélectionne les feedSize posts depuis la liste classée par pertinence
// décroissante (issue de MMR) en utilisant la courbe de la Vague de Dopamine f(x) comme index cible :
// - f(x) ≈ 1.00 (Hook initial ou Pic de Dirac) -> pioche tout en haut (targetIdx ≈ 0, meilleurs Bangers)
// - f(x) ≈ 0.50 (Plateau)                      -> pioche au milieu de la liste (ponts / découvertes modérées)
// - f(x) ≈ 0.25 (Creux de la vague)            -> pioche vers la fin (découverte / sérendipité)
// Le tirage s'effectue sans remise en préservant l'ordre de pertinence des candidats restants.
func orderFeedByDopamineWave(rankedCandidates []postCandidate, feedSize int, startIndex int) []postCandidate {
	if len(rankedCandidates) == 0 || feedSize <= 0 {
		return nil
	}
	if feedSize > len(rankedCandidates) {
		feedSize = len(rankedCandidates)
	}

	remaining := make([]postCandidate, len(rankedCandidates))
	copy(remaining, rankedCandidates)

	ordered := make([]postCandidate, 0, feedSize)
	for i := 0; i < feedSize && len(remaining) > 0; i++ {
		affinity := dopamineWave(float64(startIndex + i))
		if affinity < 0.0 {
			affinity = 0.0
		} else if affinity > 1.0 {
			affinity = 1.0
		}

		targetIdx := int(math.Round((1.0 - affinity) * float64(len(remaining)-1)))
		if targetIdx < 0 {
			targetIdx = 0
		} else if targetIdx >= len(remaining) {
			targetIdx = len(remaining) - 1
		}

		chosen := remaining[targetIdx]
		if affinity < 0.85 && targetIdx > 0 {
			chosen.IsSerendipity = true
		}
		ordered = append(ordered, chosen)

		// Retrait sans remise en préservant l'ordre décroissant de pertinence de remaining
		copy(remaining[targetIdx:], remaining[targetIdx+1:])
		remaining = remaining[:len(remaining)-1]
	}

	return ordered
}

// sprinkleFriendPosts saupoudre de façon déterministe les publications des amis directs
// dans le feed final (sans les soumettre à la compétition des mega-viraux mondiaux).
// Garantit un 1er ami dès le Top 3, un 2e dans le Top 10, puis un espacement régulier sur la page,
// tout en respectant FeedMaxPostsPerAuthor et sans jamais introduire de doublon.
func sprinkleFriendPosts(
	feed []postCandidate,
	allCandidates []postCandidate,
	friendIDs map[int64]bool,
	feedSize int,
	rng *rand.Rand,
) []postCandidate {
	if len(friendIDs) == 0 || len(allCandidates) == 0 || len(feed) == 0 {
		return feed
	}

	maxPerAuthor := variables.FeedMaxPostsPerAuthor
	maxFriendSlots := feedSize / 4 // Plafond 25% de la page (ex: max 12 posts d'amis sur 50)
	if maxFriendSlots < 2 {
		maxFriendSlots = 2
	}
	if maxFriendSlots > len(feed) {
		maxFriendSlots = len(feed)
	}

	// Collecte des candidats d'amis directs (dans l'ordre du panier : Mailbox la plus récente en tête)
	friendCandidates := make([]postCandidate, 0, maxFriendSlots)
	authorCounts := make(map[int64]int)
	seenFriendPost := make(map[int64]bool)
	for _, c := range allCandidates {
		if !friendIDs[c.AuthorID] || seenFriendPost[c.PostID] {
			continue
		}
		if maxPerAuthor > 0 && authorCounts[c.AuthorID] >= maxPerAuthor {
			continue
		}
		seenFriendPost[c.PostID] = true
		authorCounts[c.AuthorID]++
		friendCandidates = append(friendCandidates, c)
		if len(friendCandidates) >= maxFriendSlots {
			break
		}
	}

	if len(friendCandidates) == 0 {
		return feed
	}

	// Retire du feed MMR/Sérendipité les posts d'amis déjà présents pour éviter tout doublon
	baseFeed := make([]postCandidate, 0, len(feed))
	for _, c := range feed {
		if seenFriendPost[c.PostID] {
			continue
		}
		baseFeed = append(baseFeed, c)
	}

	targetLen := len(feed)
	if feedSize > 0 && targetLen > feedSize {
		targetLen = feedSize
	}

	// Calcul déterministe des positions cibles de saupoudrage :
	// - 1er ami en pos #2 ou #3 (index 1 ou 2)
	// - 2e ami en pos #7..#9 (index 6..8)
	// - suivants répartis régulièrement sur le reste de la page
	slots := make([]int, 0, len(friendCandidates))
	usedSlot := make(map[int]bool)
	addSlot := func(pos int) {
		if pos < 0 {
			pos = 0
		}
		if pos >= targetLen {
			pos = targetLen - 1
		}
		for usedSlot[pos] && pos < targetLen-1 {
			pos++
		}
		if !usedSlot[pos] {
			usedSlot[pos] = true
			slots = append(slots, pos)
		}
	}

	if len(friendCandidates) >= 1 && targetLen >= 2 {
		firstPos := 1
		if rng != nil && targetLen >= 3 {
			firstPos = 1 + rng.Intn(2) // index 1 (#2) ou 2 (#3)
		}
		addSlot(firstPos)
	}
	if len(friendCandidates) >= 2 && targetLen >= 8 {
		secondPos := 7
		if rng != nil {
			secondPos = 6 + rng.Intn(3) // index 6 (#7) à 8 (#9)
		}
		addSlot(secondPos)
	}
	remainingFriends := len(friendCandidates) - len(slots)
	if remainingFriends > 0 && targetLen > 10 {
		span := targetLen - 10
		step := float64(span) / float64(remainingFriends)
		for k := 0; k < remainingFriends; k++ {
			pos := 10 + int(float64(k)*step)
			if rng != nil && step >= 3.0 {
				pos += rng.Intn(2)
			}
			addSlot(pos)
		}
	}

	// Assemblage final en intercalant les posts d'amis dans les slots réservés
	result := make([]postCandidate, 0, targetLen)
	friendIdx := 0
	baseIdx := 0
	for pos := 0; pos < targetLen; pos++ {
		if usedSlot[pos] && friendIdx < len(friendCandidates) {
			result = append(result, friendCandidates[friendIdx])
			friendIdx++
			continue
		}
		if baseIdx < len(baseFeed) {
			result = append(result, baseFeed[baseIdx])
			baseIdx++
		} else if friendIdx < len(friendCandidates) {
			result = append(result, friendCandidates[friendIdx])
			friendIdx++
		}
	}

	return result
}
