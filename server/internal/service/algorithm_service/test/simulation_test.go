package algorithm_simulation_test

import (
	"context"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/algorithm_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/telemetry_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ############################################################################
// # SUITE DE SIMULATION & CALIBRATION (EXPORTÉE EN FICHIERS .TXT DANS reports/)
// ############################################################################

// TestSimulation_DatabaseSummaryAndMarkovGraph génère la base déterministe (~1 340 posts),
// peuple le MOST Cache + le Graphe de Markov et exporte reports/01_database_and_markov.txt.
func TestSimulation_DatabaseSummaryAndMarkovGraph(t *testing.T) {
	ctx := context.Background()
	ds := buildDeterministicDataset(domain.NowTime())
	env := seedSimulationEnvironment(t, ctx, ds, vectorModeProdCurrent)

	rw := &reportWriter{}
	writeCurrentMixingTable(rw)
	writeDatabaseSummaryAndMarkovGraph(rw, ctx, env)
	rw.Save(t, "01_database_and_markov.txt")

	for _, sp := range ds.Posts {
		score := env.GlobalScores[sp.Payload.ID]
		switch sp.Archetype {
		case "quarantine_shadowban":
			assert.Equal(t, 0.0, score, "Un auteur en quarantaine (TrustScore < 0.40) doit avoir un score global nul (post %d)", sp.Payload.ID)
		case "mega_viral_fresh":
			assert.Greater(t, score, 1.0, "Un post mega-viral récent doit obtenir un score global positif significatif (post %d)", sp.Payload.ID)
		}
	}
	assert.NotEmpty(t, env.HashtagTrends, "Le leaderboard des hashtags FR doit être peuplé")
}

// TestSimulation_PersonalizedFeeds_CurrentProdVectors exécute le pipeline complet
// pour les 10 personas (mode prod actuel) et exporte reports/02_feeds_prod_current_vectors.txt.
func TestSimulation_PersonalizedFeeds_CurrentProdVectors(t *testing.T) {
	runPersonalizedSimulation(t, vectorModeProdCurrent, "PROD_CURRENT_VECTORS", "02_feeds_prod_current_vectors.txt")
}

// TestSimulation_PersonalizedFeeds_Full224DVectors exécute le même scénario avec vecteurs 224D
// complets et exporte reports/03_feeds_full_224d_vectors.txt.
func TestSimulation_PersonalizedFeeds_Full224DVectors(t *testing.T) {
	runPersonalizedSimulation(t, vectorModeFull224D, "FULL_224D_VECTORS", "03_feeds_full_224d_vectors.txt")
}

func runPersonalizedSimulation(t *testing.T, mode vectorMode, modeLabel, reportFilename string) {
	t.Helper()
	ctx := context.Background()
	ds := buildDeterministicDataset(domain.NowTime())
	env := seedSimulationEnvironment(t, ctx, ds, mode)

	rw := &reportWriter{}
	writeCurrentMixingTable(rw)

	defaultQuotas := algorithm_service.Quotas{
		MaxCandidates: variables.TDDCandidates,
		SocialRatio:   variables.SocialRatio,
		TagRatio:      variables.TagRatio,
		GlobalRatio:   variables.GlobalRatio,
	}

	allMetrics := make([]feedCoherenceMetrics, 0, len(ds.Personas))

	for _, persona := range ds.Personas {
		opts := algorithm_service.RefreshOptions{
			UserID:        persona.ID,
			LastSeenIndex: 0,
			FetchCount:    variables.FeedPageSize,
			Quotas:        defaultQuotas,
			PersonalOpts: algorithm_service.PersonalizedFeedOptions{
				UserID:         persona.ID,
				UserVec:        persona.UserVec,
				UserConfidence: persona.ConfidenceScore,
				FriendIDs:      persona.FriendIDs,
				Date:           ds.ReferenceTime,
				Limit:          variables.TDDFeedSize,
				Lang:           persona.Lang,
				LangWeights:    persona.LangWeights,
			},
			IsForce: true,
		}

		feedIDs, err := algorithm_service.HandlePullToRefresh(ctx, opts)
		require.NoError(t, err, "HandlePullToRefresh a échoué pour %s", persona.Name)
		require.NotEmpty(t, feedIDs, "Le feed généré ne doit pas être vide pour %s", persona.Name)

		metrics := evaluateAndWriteFeed(rw, modeLabel, env, persona, feedIDs)
		allMetrics = append(allMetrics, metrics)

		assert.Equal(t, 0, metrics.DuplicatePosts, "Aucun doublon toléré dans le feed de %s", persona.Name)
		assert.Equal(t, 0, metrics.ForeignLangPosts, "Isolation linguistique violée pour %s", persona.Name)
		assert.Equal(t, 0, metrics.QuarantinePosts, "Un post en quarantaine ne doit pas remonter dans le feed de %s", persona.Name)
	}

	writePersonasSummaryTable(rw, modeLabel, allMetrics)
	rw.Save(t, reportFilename)
}

// TestSimulation_ScrollExtensionAndBufferRotation simule Page 1 -> Page 2 -> Pull-to-Refresh Anti-Spam
// sur Chloé (Cuisine -> Pont Voyage) et exporte reports/04_scroll_and_rotation.txt.
func TestSimulation_ScrollExtensionAndBufferRotation(t *testing.T) {
	ctx := context.Background()
	ds := buildDeterministicDataset(domain.NowTime())
	env := seedSimulationEnvironment(t, ctx, ds, vectorModeFull224D)

	rw := &reportWriter{}
	writeCurrentMixingTable(rw)

	chloe := ds.Personas[2] // 03. Chloé (Cuisine -> Pont Voyage/Sport)
	quotas := algorithm_service.Quotas{
		MaxCandidates: variables.TDDCandidates,
		SocialRatio:   variables.SocialRatio,
		TagRatio:      variables.TagRatio,
		GlobalRatio:   variables.GlobalRatio,
	}

	baseOpts := algorithm_service.RefreshOptions{
		UserID:        chloe.ID,
		LastSeenIndex: 0,
		FetchCount:    variables.FeedPageSize,
		Quotas:        quotas,
		PersonalOpts: algorithm_service.PersonalizedFeedOptions{
			UserID:         chloe.ID,
			UserVec:        chloe.UserVec,
			UserConfidence: chloe.ConfidenceScore,
			FriendIDs:      chloe.FriendIDs,
			Date:           ds.ReferenceTime,
			Limit:          variables.TDDFeedSize,
			Lang:           chloe.Lang,
			LangWeights:    chloe.LangWeights,
		},
		IsForce: true,
	}

	// 1. Page 1 (Tampon A, index 0..49)
	page1, err := algorithm_service.HandlePullToRefresh(ctx, baseOpts)
	require.NoError(t, err)
	require.NotEmpty(t, page1)
	state1, err := algorithm_service.GetUserFeedState(ctx, chloe.ID)
	require.NoError(t, err)
	assert.Equal(t, "A", state1.ActiveFeed)
	m1 := evaluateAndWriteFeed(rw, "SCROLL_PAGE_1_BUFFER_A", env, chloe, page1)

	// 2. Page 2 (Scroll continu : Fusion B/C + Extension, index 50..99)
	scrollOpts := baseOpts
	scrollOpts.IsForce = false
	scrollOpts.LastSeenIndex = len(page1)
	page2, err := algorithm_service.HandlePullToRefresh(ctx, scrollOpts)
	require.NoError(t, err)
	require.NotEmpty(t, page2)
	m2 := evaluateAndWriteFeed(rw, "SCROLL_PAGE_2_EXTENSION_A", env, chloe, page2)

	p1Set := make(map[int64]bool, len(page1))
	for _, id := range page1 {
		p1Set[id] = true
	}
	overlap12 := 0
	for _, id := range page2 {
		if p1Set[id] {
			overlap12++
		}
	}
	rw.Writef("\n[SCROLL] Overlap Page 1 vs Page 2 = %d / %d posts\n", overlap12, len(page2))

	// 3. Pull-to-Refresh Anti-Spam (< 30m) -> Rotation A -> B
	rotOpts := baseOpts
	rotOpts.IsForce = true
	rotOpts.LastSeenIndex = 15
	feedB, err := algorithm_service.HandlePullToRefresh(ctx, rotOpts)
	require.NoError(t, err)
	stateB, err := algorithm_service.GetUserFeedState(ctx, chloe.ID)
	require.NoError(t, err)
	assert.Equal(t, "B", stateB.ActiveFeed, "Un Pull-to-Refresh < 30m doit faire tourner le tampon de A vers B")
	mB := evaluateAndWriteFeed(rw, "ANTISPAM_ROTATION_BUFFER_B", env, chloe, feedB)

	writePersonasSummaryTable(rw, "SCROLL_ET_ROTATION_CHLOE", []feedCoherenceMetrics{m1, m2, mB})
	rw.Save(t, "04_scroll_and_rotation.txt")
}

// TestSimulation_MultiLangAdaptation vérifie l'apprentissage dynamique de la jauge linguistique
// (90% FR / 10% EN au départ -> lectures cognitives EN/ES -> ghost-scrolls -> convergence)
// et exporte reports/05_multilang_adaptation.txt.
func TestSimulation_MultiLangAdaptation(t *testing.T) {
	rw := &reportWriter{}
	rw.Write("\n================================================================================\n")
	rw.Write("  SIMULATION D'APPRENTISSAGE MULTI-LANGUES ADAPTATIF (EMA)\n")
	rw.Write("================================================================================\n")

	weights := telemetry_service.InitDefaultLangWeights(variables.LangFR)
	rw.Writef("  [T0 - Cold Start FR (9 langues)]      %s\n", formatLangWeights(variables.LangFR, weights))
	assert.Len(t, weights, len(variables.SupportedLanguageCodes))
	assert.InDelta(t, 0.90, weights[variables.LangFR], 1e-6)
	expectedOther := 0.10 / float64(len(variables.SupportedLanguageCodes)-1)
	assert.InDelta(t, expectedOther, weights[variables.LangEN], 1e-6)
	assert.InDelta(t, expectedOther, weights[variables.LangES], 1e-6)

	// 25 lectures cognitives (>= 1500ms) en Anglais -> la part EN doit monter nettement
	for i := 0; i < 25; i++ {
		weights = telemetry_service.UpdateLangWeightsFromEvent(weights, variables.LangFR, variables.LangEN, true, false)
	}
	rw.Writef("  [T1 - Après 25 vues cognitives EN]    %s\n", formatLangWeights(variables.LangFR, weights))
	assert.Greater(t, weights[variables.LangEN], 0.20, "25 vues cognitives EN doivent augmenter la part EN")

	// 20 lectures cognitives en Espagnol -> profil trilingue FR/EN/ES
	for i := 0; i < 20; i++ {
		weights = telemetry_service.UpdateLangWeightsFromEvent(weights, variables.LangFR, variables.LangES, true, false)
	}
	rw.Writef("  [T2 - Après 20 vues cognitives ES]    %s\n", formatLangWeights(variables.LangFR, weights))
	assert.Greater(t, weights[variables.LangES], 0.15, "20 vues cognitives ES doivent faire émerger l'espagnol")

	// 15 ghost-scrolls (< 500ms) sur l'Espagnol -> l'espagnol redescend vers la langue principale
	esBeforeSkip := weights[variables.LangES]
	for i := 0; i < 15; i++ {
		weights = telemetry_service.UpdateLangWeightsFromEvent(weights, variables.LangFR, variables.LangES, false, true)
	}
	rw.Writef("  [T3 - Après 15 ghost-scrolls ES]      %s\n", formatLangWeights(variables.LangFR, weights))
	assert.Less(t, weights[variables.LangES], esBeforeSkip, "Les ghost-scrolls sur une langue secondaire doivent réduire son poids")

	rw.Write("================================================================================\n")
	rw.Save(t, "05_multilang_adaptation.txt")
}
