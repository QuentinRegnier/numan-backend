package algorithm_simulation_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/service/algorithm_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/stretchr/testify/require"
)

// ############################################################################
// # RAPPORTS DE DIAGNOSTIC & AUDIT HUMAIN (EXPORTÉS EN FICHIERS .TXT)
// ############################################################################

// reportWriter accumule le rapport complet d'un scénario avant de l'écrire en .txt.
type reportWriter struct {
	sb strings.Builder
}

func (rw *reportWriter) Write(s string) {
	rw.sb.WriteString(s)
}

func (rw *reportWriter) Writef(format string, args ...any) {
	rw.sb.WriteString(fmt.Sprintf(format, args...))
}

func (rw *reportWriter) Save(t *testing.T, filename string) string {
	t.Helper()
	reportsDir := filepath.Join("reports")
	require.NoError(t, os.MkdirAll(reportsDir, 0o755))
	outPath := filepath.Join(reportsDir, filename)
	require.NoError(t, os.WriteFile(outPath, []byte(rw.sb.String()), 0o644))
	absPath, err := filepath.Abs(outPath)
	if err == nil {
		t.Logf("Rapport généré : %s", absPath)
		return absPath
	}
	t.Logf("Rapport généré : %s", outPath)
	return outPath
}

// writeCurrentMixingTable écrit toutes les variables actives du MOST Cache,
// du Feed Cache, de l'Algo Global, de l'Algo Personnalisé et du Graphe Markov.
func writeCurrentMixingTable(rw *reportWriter) {
	rw.Write("\n================================================================================\n")
	rw.Write("  TABLE DE MIXAGE ACTIVE (MOST CACHE / FEED CACHE / ALGO RECOMMANDATION)\n")
	rw.Write("================================================================================\n")
	rw.Writef("  [MOST CACHE]    MaxStrict=%d | MaxTag=%d | MaxPostsPerTagRAM=%d | TDDMaxZSET=%d\n",
		variables.MaxStrictElements, variables.MaxTagElements, variables.MaxPostsPerTagInRAM, variables.TDDMaxZSET)
	rw.Writef("                  IndirectTagWeight=%.2f | HashtagWindow=%.1fh | SigmaHours=%.1fh\n",
		variables.IndirectTagScoreWeight, variables.TDDHashtagWindowHours, variables.TDDSigmaHours)
	rw.Writef("  [FEED CACHE]    SocialRatio=%.2f | TagRatio=%.2f | GlobalRatio=%.2f | Candidates=%d | FeedSize=%d | PageSize=%d\n",
		variables.SocialRatio, variables.TagRatio, variables.GlobalRatio, variables.TDDCandidates, variables.TDDFeedSize, variables.FeedPageSize)
	rw.Writef("                  ReloadDelay=%s | MailboxMaxPerAuthor=%d | FeedMaxPerAuthor=%d | FanOutVIP=%d\n",
		variables.FeedReloadDelay, variables.MailboxMaxPostsPerAuthor, variables.FeedMaxPostsPerAuthor, variables.FanOutVIPThreshold)
	rw.Writef("  [ALGO GLOBAL]   w_like=%.2f | w_comment=%.2f | w_view=%.2f | w_media=%.2f\n",
		variables.TDDWeightLike, variables.TDDWeightComment, variables.TDDWeightView, variables.TDDWeightMedia)
	rw.Writef("                  alpha=%.2f | beta=%.2f | theta=%.2fh | T_grace=%.1fh | lambda_decay=%.3f\n",
		variables.TDDAlpha, variables.TDDBeta, variables.TDDTheta, variables.TDDTGrace, variables.TDDLambdaDecay)
	rw.Writef("                  phi_media=%.2f | phi_grade=%.2f (max=%.1f) | phi_reported=%.2f | gamma_auth=%.2f\n",
		variables.TDDPhiMedia, variables.TDDPhiGrade, variables.TDDGradeMax, variables.TDDPhiReported, variables.TDDGammaAuth)
	rw.Writef("  [ALGO PERSO]    rho=%.2f | eta(friend)=%.2f | eta_P(pearson)=%.2f | lambda_MMR=%.2f | LSH_thresh=%.2f | delta_inval=%.2f\n",
		variables.TDDRho, variables.TDDEta, variables.TDDEtaP, variables.TDDLambdaMMR, variables.TDDLSHConfidenceThreshold, variables.TDDDeltaInvalid)
	rw.Writef("  [MARKOV GRAPH]  decay_lambda=%.3f | learning_alpha=%.2f | survival_eps=%.4f | min_len=%d\n",
		variables.GraphDecayLambda, variables.GraphLearningAlpha, variables.GraphSurvivalEps, variables.GraphTagMinLength)
	rw.Write("================================================================================\n")
}

// writeDatabaseSummaryAndMarkovGraph écrit la synthèse de la base (~1 340 posts) :
// 1. Statistiques globales, par thème et par archétype
// 2. Top 30 global S(p,t) + échantillon des cas limites (signalés, quarantaine, post-grâce)
// 3. Top 20 du Leaderboard Hashtags T(h,t)
// 4. Carte des ponts inter-thèmes appris par le Graphe de Markov
func writeDatabaseSummaryAndMarkovGraph(rw *reportWriter, ctx context.Context, env *seededEnvironment) {
	type row struct {
		post  simPost
		score float64
	}
	rows := make([]row, 0, len(env.Dataset.Posts))
	themeCounts := make(map[string]int)
	archCounts := make(map[string]int)
	var totalLikes, totalComments, totalViews, totalClicks int64
	var totalDwellMs float64

	for _, sp := range env.Dataset.Posts {
		rows = append(rows, row{post: sp, score: env.GlobalScores[sp.Payload.ID]})
		themeCounts[sp.Theme]++
		archCounts[sp.Archetype]++
		totalLikes += int64(sp.Payload.LikeCount)
		totalComments += int64(sp.Payload.CommentCount)
		totalViews += int64(sp.Payload.ViewCount)
		totalClicks += int64(sp.Payload.TelemetryClicks)
		totalDwellMs += sp.Payload.TelemetryDwellSum
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].score == rows[j].score {
			return rows[i].post.Payload.ID < rows[j].post.Payload.ID
		}
		return rows[i].score > rows[j].score
	})

	rw.Write("\n================================================================================\n")
	rw.Writef("  SYNTHÈSE DE LA BASE DE TEST (%d posts | %d auteurs | %d personas)\n",
		len(rows), len(env.Dataset.Authors), len(env.Dataset.Personas))
	rw.Write("================================================================================\n")
	avgDwellPerView := 0.0
	if totalViews > 0 {
		avgDwellPerView = totalDwellMs / float64(totalViews)
	}
	rw.Writef("  • Volume cumulé : %d likes | %d commentaires | %d vues | %d clics | dwell moyen = %.0f ms/vue\n",
		totalLikes, totalComments, totalViews, totalClicks, avgDwellPerView)

	var thKeys []string
	for k := range themeCounts {
		thKeys = append(thKeys, k)
	}
	sort.Strings(thKeys)
	var thParts []string
	for _, k := range thKeys {
		thParts = append(thParts, fmt.Sprintf("%s=%d", k, themeCounts[k]))
	}
	rw.Writef("  • Par thème     : %s\n", strings.Join(thParts, " | "))

	var archKeys []string
	for k := range archCounts {
		archKeys = append(archKeys, k)
	}
	sort.Strings(archKeys)
	var archParts []string
	for _, k := range archKeys {
		archParts = append(archParts, fmt.Sprintf("%s=%d", k, archCounts[k]))
	}
	rw.Writef("  • Par archétype : %s\n", strings.Join(archParts, " | "))

	// Top 30 global S(p,t)
	rw.Write("\n  [TOP 30 MONDIAL — SCORE GLOBAL S(p,t) DANS MOST CACHE]\n")
	rw.Writef("  %-4s | %-6s | %-15s | %-18s | %-16s | %-6s | %-15s | %-6s | %-8s | %s\n",
		"Rang", "PostID", "Thème(s)", "Archétype", "Auteur", "Âge", "L / C / V", "Dwell", "S(p,t)", "Tags")
	rw.Write("  -----+--------+-----------------+--------------------+------------------+--------+-----------------+--------+----------+---------------------\n")
	topN := 30
	if len(rows) < topN {
		topN = len(rows)
	}
	for idx := 0; idx < topN; idx++ {
		r := rows[idx]
		p := r.post.Payload
		thLabel := r.post.Theme
		if r.post.SecondaryTheme != "" {
			thLabel = r.post.Theme + "+" + r.post.SecondaryTheme
		}
		dwell := 0.0
		if p.ViewCount > 0 {
			dwell = p.TelemetryDwellSum / float64(p.ViewCount) / 1000.0
		}
		rw.Writef("  #%-3d | %-6d | %-15s | %-18s | %-16s | %5.1fh | %4d/%3d/%6d | %4.1fs | %8.2f | %s\n",
			idx+1, p.ID, thLabel, r.post.Archetype, r.post.Author.Username,
			r.post.AgeHours, p.LikeCount, p.CommentCount, p.ViewCount, dwell, r.score,
			strings.Join(extractSemanticTags(p.Hashtags), ","))
	}

	// Top 20 Leaderboard Hashtags T(h,t)
	type tagRow struct {
		tag   string
		score float64
	}
	var lb []tagRow
	for tag, sc := range env.HashtagTrends {
		lb = append(lb, tagRow{tag: tag, score: sc})
	}
	sort.Slice(lb, func(i, j int) bool { return lb[i].score > lb[j].score })
	rw.Write("\n  [LEADERBOARD HASHTAGS FR — T(h,t) Top 20]\n  ")
	lbLim := 20
	if len(lb) < lbLim {
		lbLim = len(lb)
	}
	for i := 0; i < lbLim; i++ {
		if i > 0 {
			rw.Write(" | ")
		}
		rw.Writef("#%d %s(%.0f)", i+1, lb[i].tag, lb[i].score)
	}
	rw.Write("\n")

	// Carte des ponts inter-thèmes émergents dans le Graphe de Markov
	type markovEdge struct {
		fromTag, fromTheme string
		toTag, toTheme     string
		weight             float64
	}
	var crossEdges []markovEdge
	seenPairs := make(map[string]bool)
	for _, th := range env.Dataset.Themes {
		for _, tag := range th.Tags {
			neighbors := cache_service.GetRelatedTagsLazy(ctx, tag, variables.LangFR)
			for nTag, w := range neighbors {
				nTheme := env.TagToTheme[nTag]
				if nTheme == "" || nTheme == th.Name {
					continue
				}
				pairKey := tag + "->" + nTag
				if tag > nTag {
					pairKey = nTag + "->" + tag
				}
				if seenPairs[pairKey] {
					continue
				}
				seenPairs[pairKey] = true
				crossEdges = append(crossEdges, markovEdge{
					fromTag: tag, fromTheme: th.Name,
					toTag: nTag, toTheme: nTheme,
					weight: w,
				})
			}
		}
	}
	sort.Slice(crossEdges, func(i, j int) bool { return crossEdges[i].weight > crossEdges[j].weight })
	rw.Writef("\n  [GRAPHE DE MARKOV — TOP 25 PONTS INTER-THÈMES APPRIS (%d arêtes inter-thèmes détectées)]\n", len(crossEdges))
	edgeLim := 25
	if len(crossEdges) < edgeLim {
		edgeLim = len(crossEdges)
	}
	for i := 0; i < edgeLim; i++ {
		e := crossEdges[i]
		rw.Writef("  • %-12s (%-9s) <---> %-12s (%-9s) | poids Markov W = %.3f\n",
			e.fromTag, e.fromTheme, e.toTag, e.toTheme, e.weight)
	}
	rw.Write("================================================================================\n")
}

// feedCoherenceMetrics résume les indicateurs de qualité, de ponts 1-Hop et de sérendipité d'un feed.
type feedCoherenceMetrics struct {
	PersonaName                                  string
	TotalPosts                                   int
	DirectTagMatches                             int
	AdjacentBridgePosts                          int
	PureSerendipityPosts                         int
	FriendPosts                                  int
	VIPPosts                                     int
	QuarantinePosts                              int
	ForeignLangPosts                             int
	DuplicatePosts                               int
	UniqueAuthors                                int
	MaxPostsPerAuthor                            int
	AvgCosineTop10                               float64
	AvgCosineAll                                 float64
	AvgCosineDataset                             float64
	DirectTop10, AdjacentTop10, SerendipTop10    int
	DirectMid20, AdjacentMid20, SerendipMid20    int
	DirectTail20, AdjacentTail20, SerendipTail20 int
	FreshUnder6h                                 int
	Between6hAnd24h                              int
	Between24hAnd72h                             int
	OlderThan72h                                 int
	ThemeDistribution                            map[string]int
	LangDistribution                             map[int]int
}

// evaluateAndWriteFeed analyse un feed généré pour un persona et écrit le rapport détaillé dans rw.
func evaluateAndWriteFeed(rw *reportWriter, label string, env *seededEnvironment, persona simPersona, feedIDs []int64) feedCoherenceMetrics {
	topTagSet := make(map[string]bool, len(persona.TopTags))
	for _, tg := range persona.TopTags {
		topTagSet[tg] = true
	}
	prefThemeSet := make(map[string]bool, len(persona.PreferredThemes))
	for _, th := range persona.PreferredThemes {
		prefThemeSet[th] = true
	}
	adjThemeSet := make(map[string]bool, len(persona.AdjacentThemes))
	for _, th := range persona.AdjacentThemes {
		adjThemeSet[th] = true
	}
	vipSet := make(map[int64]bool, len(persona.FollowedVIPIDs))
	for _, id := range persona.FollowedVIPIDs {
		vipSet[id] = true
	}
	mailboxSet := make(map[int64]bool, len(persona.MailboxPosts))
	for _, mb := range persona.MailboxPosts {
		mailboxSet[mb.PostID] = true
	}

	metrics := feedCoherenceMetrics{
		PersonaName:       persona.Name,
		TotalPosts:        len(feedIDs),
		ThemeDistribution: make(map[string]int),
		LangDistribution:  make(map[int]int),
	}

	var datasetCosSum float64
	var datasetFRCount int
	for _, sp := range env.Dataset.Posts {
		if sp.Payload.Lang == persona.Lang {
			datasetCosSum += cosineSimilarity(persona.UserVec, env.ContentVectors[sp.Payload.ID])
			datasetFRCount++
		}
	}
	if datasetFRCount > 0 {
		metrics.AvgCosineDataset = datasetCosSum / float64(datasetFRCount)
	}

	seenIDs := make(map[int64]bool, len(feedIDs))
	authorCounts := make(map[int64]int)
	var cosSumAll, cosSumTop10 float64
	top10Count := 0

	rw.Write("\n--------------------------------------------------------------------------------\n")
	rw.Writef("  FEED [%s] — %s\n", label, persona.Name)
	rw.Writef("  %s\n", persona.Description)
	rw.Writef("  TopTags=%v | Voisins=%v | Conf=%.2f | Amis=%d | VIP=%d | JaugeLang=%s\n",
		persona.TopTags, persona.AdjacentThemes, persona.ConfidenceScore, len(persona.FriendIDs), len(persona.FollowedVIPIDs), formatLangWeights(persona.Lang, persona.LangWeights))
	rw.Write("--------------------------------------------------------------------------------\n")
	rw.Writef("  %-4s | %-6s | %-6s | %-4s | %-7s | %-15s | %-18s | %-16s | %-4s | %-7s | %-6s | %-6s | %-7s | %s\n",
		"Pos", "f(x)", "PostID", "Lang", "Origine", "Thème(s)", "Archétype", "Auteur", "Rel", "S(p,t)", "Cos(u)", "Âge", "Affin.", "Tags")
	rw.Write("  -----+--------+--------+------+---------+-----------------+--------------------+------------------+------+---------+--------+--------+---------+---------------------\n")

	for idx, pid := range feedIDs {
		if seenIDs[pid] {
			metrics.DuplicatePosts++
		}
		seenIDs[pid] = true

		sp, ok := env.Dataset.PostsByID[pid]
		if !ok {
			rw.Writef("  #%-3d | %-6d | [INCONNU]\n", idx+1, pid)
			continue
		}

		p := sp.Payload
		authorCounts[p.UserID]++
		if authorCounts[p.UserID] > metrics.MaxPostsPerAuthor {
			metrics.MaxPostsPerAuthor = authorCounts[p.UserID]
		}
		metrics.ThemeDistribution[sp.Theme]++
		metrics.LangDistribution[p.Lang]++

		if sp.Author.Role == "quarantine" {
			metrics.QuarantinePosts++
		}
		// Une langue est "inattendue" uniquement si elle n'est pas autorisée dans LangWeights (ou != persona.Lang en mono-langue)
		if len(persona.LangWeights) == 0 {
			if p.Lang != persona.Lang {
				metrics.ForeignLangPosts++
			}
		} else if _, allowed := persona.LangWeights[p.Lang]; !allowed {
			metrics.ForeignLangPosts++
		}

		rel := "-"
		if persona.FriendIDs[p.UserID] {
			rel = "AMI"
			metrics.FriendPosts++
		} else if vipSet[p.UserID] {
			rel = "VIP"
			metrics.VIPPosts++
		}

		semTags := extractSemanticTags(p.Hashtags)
		hasDirectTag := false
		for _, tg := range semTags {
			if topTagSet[tg] {
				hasDirectTag = true
				break
			}
		}

		zoneLabel := "DECOUV"
		isDirect := hasDirectTag || prefThemeSet[sp.Theme] || persona.FriendIDs[p.UserID]
		isAdjacent := !isDirect && (adjThemeSet[sp.Theme] || (sp.SecondaryTheme != "" && (prefThemeSet[sp.SecondaryTheme] || adjThemeSet[sp.SecondaryTheme])))
		if isDirect {
			zoneLabel = "DIRECT"
			metrics.DirectTagMatches++
		} else if isAdjacent {
			zoneLabel = "PROCHE"
			metrics.AdjacentBridgePosts++
		} else {
			metrics.PureSerendipityPosts++
		}

		switch {
		case idx < 10:
			if isDirect {
				metrics.DirectTop10++
			} else if isAdjacent {
				metrics.AdjacentTop10++
			} else {
				metrics.SerendipTop10++
			}
		case idx < 30:
			if isDirect {
				metrics.DirectMid20++
			} else if isAdjacent {
				metrics.AdjacentMid20++
			} else {
				metrics.SerendipMid20++
			}
		default:
			if isDirect {
				metrics.DirectTail20++
			} else if isAdjacent {
				metrics.AdjacentTail20++
			} else {
				metrics.SerendipTail20++
			}
		}

		cos := cosineSimilarity(persona.UserVec, env.ContentVectors[pid])
		cosSumAll += cos
		if idx < 10 {
			cosSumTop10 += cos
			top10Count++
		}

		switch {
		case sp.AgeHours < 6:
			metrics.FreshUnder6h++
		case sp.AgeHours < 24:
			metrics.Between6hAnd24h++
		case sp.AgeHours < 72:
			metrics.Between24hAnd72h++
		default:
			metrics.OlderThan72h++
		}

		thLabel := sp.Theme
		if sp.SecondaryTheme != "" {
			thLabel = sp.Theme + "+" + sp.SecondaryTheme
		}
		originLabel := "CACHE"
		if mailboxSet[pid] {
			originLabel = "MAILBOX"
		}
		waveVal := algorithm_service.DopamineWave(float64(idx)) * 100.0
		waveStr := fmt.Sprintf("%4.0f%% ", waveVal)
		if waveVal >= 85.0 {
			waveStr = fmt.Sprintf("%4.0f%%*", waveVal) // Hook initial ou Pic de Dirac
		}
		rw.Writef("  #%-3d | %-6s | %-6d | %-4s | %-7s | %-15s | %-18s | %-16s | %-4s | %7.2f | %6.3f | %5.1fh | %-7s | %s\n",
			idx+1, waveStr, p.ID, variables.LangToISO(p.Lang), originLabel, thLabel, sp.Archetype, sp.Author.Username, rel,
			env.GlobalScores[pid], cos, sp.AgeHours, zoneLabel, strings.Join(semTags, ","))
	}

	metrics.UniqueAuthors = len(authorCounts)
	if metrics.TotalPosts > 0 {
		metrics.AvgCosineAll = cosSumAll / float64(metrics.TotalPosts)
	}
	if top10Count > 0 {
		metrics.AvgCosineTop10 = cosSumTop10 / float64(top10Count)
	}

	pct := func(n int) float64 {
		if metrics.TotalPosts == 0 {
			return 0
		}
		return float64(n) * 100.0 / float64(metrics.TotalPosts)
	}

	themeNames := make([]string, 0, len(metrics.ThemeDistribution))
	for k := range metrics.ThemeDistribution {
		themeNames = append(themeNames, k)
	}
	sort.Strings(themeNames)
	var themeParts []string
	for _, k := range themeNames {
		themeParts = append(themeParts, fmt.Sprintf("%s=%d(%.0f%%)", k, metrics.ThemeDistribution[k], pct(metrics.ThemeDistribution[k])))
	}

	rw.Write("  ------------------------------------------------------------------------------\n")
	rw.Writef("  [MÉTRIQUES — %s]\n", persona.Name)
	rw.Writef("  • Total=%d | Doublons=%d | Auteurs uniques=%d (max/auteur=%d, plafond=%d) | Amis=%d | VIP=%d\n",
		metrics.TotalPosts, metrics.DuplicatePosts, metrics.UniqueAuthors, metrics.MaxPostsPerAuthor,
		variables.FeedMaxPostsPerAuthor, metrics.FriendPosts, metrics.VIPPosts)
	rw.Writef("  • Pertinence : DIRECT=%d (%.1f%%) | PROCHE/PONT=%d (%.1f%%) | DÉCOUVERTE=%d (%.1f%%)\n",
		metrics.DirectTagMatches, pct(metrics.DirectTagMatches),
		metrics.AdjacentBridgePosts, pct(metrics.AdjacentBridgePosts),
		metrics.PureSerendipityPosts, pct(metrics.PureSerendipityPosts))
	rw.Writef("  • Vague Dopamine (Direct/Proche/Découv) : Top10=[%d/%d/%d] | Pos11-30=[%d/%d/%d] | Pos31-50=[%d/%d/%d]\n",
		metrics.DirectTop10, metrics.AdjacentTop10, metrics.SerendipTop10,
		metrics.DirectMid20, metrics.AdjacentMid20, metrics.SerendipMid20,
		metrics.DirectTail20, metrics.AdjacentTail20, metrics.SerendipTail20)
	rw.Writef("  • Vecteur    : Cos Top10=%.4f | Feed=%.4f | Dataset=%.4f (Gain=%+.4f)\n",
		metrics.AvgCosineTop10, metrics.AvgCosineAll, metrics.AvgCosineDataset, metrics.AvgCosineAll-metrics.AvgCosineDataset)
	rw.Writef("  • Fraîcheur  : <6h=%d | 6-24h=%d | 24-72h=%d | >72h=%d | Garde-fous: Quarant=%d, LangErr=%d\n",
		metrics.FreshUnder6h, metrics.Between6hAnd24h, metrics.Between24hAnd72h, metrics.OlderThan72h,
		metrics.QuarantinePosts, metrics.ForeignLangPosts)
	rw.Writef("  • Thèmes     : %s\n", strings.Join(themeParts, " | "))
	rw.Writef("  • Langues    : %s (cible: %s)\n", formatLangDist(metrics.LangDistribution, metrics.TotalPosts), formatLangWeights(persona.Lang, persona.LangWeights))
	rw.Write("--------------------------------------------------------------------------------\n")

	return metrics
}

func formatLangWeights(primary int, weights map[int]float64) string {
	if len(weights) == 0 {
		return fmt.Sprintf("%s=100%% (strict)", variables.LangToISO(primary))
	}
	codes := make([]int, 0, len(weights))
	for c := range weights {
		codes = append(codes, c)
	}
	sort.Ints(codes)
	parts := make([]string, 0, len(codes))
	for _, c := range codes {
		parts = append(parts, fmt.Sprintf("%s=%.0f%%", variables.LangToISO(c), weights[c]*100.0))
	}
	return strings.Join(parts, "/")
}

func formatLangDist(dist map[int]int, total int) string {
	if total == 0 || len(dist) == 0 {
		return "-"
	}
	codes := make([]int, 0, len(dist))
	for c := range dist {
		codes = append(codes, c)
	}
	sort.Ints(codes)
	parts := make([]string, 0, len(codes))
	for _, c := range codes {
		parts = append(parts, fmt.Sprintf("%s=%d(%.0f%%)", variables.LangToISO(c), dist[c], float64(dist[c])*100.0/float64(total)))
	}
	return strings.Join(parts, " | ")
}

// writePersonasSummaryTable écrit un tableau de synthèse compact comparant les 10 personas.
func writePersonasSummaryTable(rw *reportWriter, modeLabel string, allMetrics []feedCoherenceMetrics) {
	rw.Write("\n================================================================================\n")
	rw.Writef("  TABLEAU RÉCAPITULATIF DES 10 PERSONAS [%s]\n", modeLabel)
	rw.Write("================================================================================\n")
	rw.Writef("  %-44s | %-6s | %-6s | %-6s | %-4s | %-4s | %-6s | %-7s | %-7s\n",
		"Persona", "Direct", "Proche", "Decouv", "Ami", "VIP", "MaxAut", "CosT10", "GainCos")
	rw.Write("  ---------------------------------------------+--------+--------+--------+------+------+--------+---------+--------\n")
	for _, m := range allMetrics {
		pct := func(n int) float64 {
			if m.TotalPosts == 0 {
				return 0
			}
			return float64(n) * 100.0 / float64(m.TotalPosts)
		}
		rw.Writef("  %-44s | %5.1f%% | %5.1f%% | %5.1f%% | %4d | %4d | %3d/%-2d | %7.4f | %+7.4f\n",
			m.PersonaName,
			pct(m.DirectTagMatches), pct(m.AdjacentBridgePosts), pct(m.PureSerendipityPosts),
			m.FriendPosts, m.VIPPosts, m.MaxPostsPerAuthor, m.UniqueAuthors,
			m.AvgCosineTop10, m.AvgCosineAll-m.AvgCosineDataset)
	}
	rw.Write("================================================================================\n")
}
