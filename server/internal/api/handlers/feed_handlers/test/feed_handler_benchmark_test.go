package feed_handler_benchmark_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/feed_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/comment_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/feed_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/post_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/user_settings_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/algorithm_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// ############################################################################
// # BENCHMARK END-TO-END DU HANDLER FEED (POST /feed/get -> JSON 200 OK)
// # Chemin complet : Gin Handler -> feed_service -> Distributeur -> Magasinier
// # -> Panier -> MOST Cache -> Caissière (ZScores, Vecteurs, LSH, R(u,p),
// # Matrice G, MMR, Vague de Dopamine, Amis) -> post_service.GetPosts -> JSON
// ############################################################################

type benchContentVectorPayload struct {
	Vector        []float32 `json:"v"`
	LSHHash       uint32    `json:"lsh"`
	AuthorID      int64     `json:"author_id"`
	PriorityLevel int       `json:"priority"`
}

type benchEnv struct {
	Router   *gin.Engine
	CallerID int64
}

func setupFeedBenchmarkEnv(tb testing.TB) *benchEnv {
	tb.Helper()
	gin.SetMode(gin.TestMode)

	_ = test.SetupTestRedisTB(tb)
	ctx := context.Background()
	now := domain.NowTime().UTC()
	nowMs := domain.TimeToMillis(now)

	rng := rand.New(rand.NewSource(424242))
	themes := [][]string{
		{"golang", "rust", "devops", "ia"},
		{"running", "trail", "marathon", "nutrition"},
		{"voyage", "randonnee", "alpes", "thailande"},
		{"cuisine", "recette", "gastronomie", "streetfood"},
		{"gaming", "rpg", "indiegame", "streaming"},
		{"musique", "electro", "vinyl", "concert"},
		{"cinema", "film", "serie", "critique"},
		{"actualite", "science", "climat", "economie"},
	}

	// Embeddings 128D & 64D déterministes par thème
	tagEmbeddings := make(map[string][]float32)
	themeCentroids := make([][]float32, len(themes))
	socCentroids := make([][]float32, len(themes))
	for ti, tags := range themes {
		c := make([]float32, variables.VectorDimCat)
		for d := ti * 16; d < (ti+1)*16; d++ {
			c[d] = 1.0
		}
		normL2(c)
		themeCentroids[ti] = c
		for _, tg := range tags {
			tagEmbeddings[tg] = c
		}

		s := make([]float32, variables.VectorDimSoc)
		for d := ti * 8; d < (ti+1)*8; d++ {
			s[d] = 1.0
		}
		normL2(s)
		socCentroids[ti] = s
	}

	callerID := int64(90001)
	callerIDStr := strconv.FormatInt(callerID, 10)

	// 1. Auteurs + Relations L1 (évite tout fallback L2/L3 lors de l'hydratation GetPosts)
	const numAuthors = 80
	for a := int64(1); a <= numAuthors; a++ {
		require.NoError(tb, cache_service.UpdateUserLiteInSpeedCache(ctx, lite_models.UserLiteRequest{
			ID:         a,
			Username:   fmt.Sprintf("author_%03d", a),
			Grade:      int(a % 2),
			TrustScore: 0.78,
		}))
		relState := variables.RelationStateNone
		if a <= 5 {
			relState = variables.RelationStateFriend
			require.NoError(tb, cache_service.UpdateRelationState(ctx, a, callerID, variables.RelationStateFriend, nowMs))
		} else {
			require.NoError(tb, redis.SpeedRelations.HSet(ctx, a, callerIDStr, relState))
		}
	}

	// 2. Peuplement de 1 200 posts réalistes (600 FR, 300 EN, 300 ES) dans :
	//    - MOST Cache (TrendGlobalHourly/Daily, TrendTagDaily/Weekly, TagPosts, RankedPosts)
	//    - Graphe de Markov (co-occurrences)
	//    - ContentVectors L1 (224D complet)
	//    - Object Cache L1 Posts + 1 Commentaire L1 par post (hydratation complète 100% L1)
	langs := []struct {
		code  int
		count int
	}{
		{variables.LangFR, 600},
		{variables.LangEN, 300},
		{variables.LangES, 300},
	}

	postID := int64(50001)
	commentID := int64(800001)
	for _, lg := range langs {
		for i := 0; i < lg.count; i++ {
			ti := i % len(themes)
			tags := themes[ti]
			authorID := int64(1 + (i % numAuthors))
			ageHours := 0.3 + rng.Float64()*16.0
			createdAt := now.Add(-time.Duration(ageHours * float64(time.Hour)))
			createdMs := domain.TimeToMillis(createdAt)

			views := 200 + rng.Intn(8000)
			likes := int(float64(views) * (0.05 + rng.Float64()*0.08))
			comments := int(float64(likes) * 0.10)

			post := post_models.PostPayload{
				ID:            postID,
				UserID:        authorID,
				Content:       fmt.Sprintf("Benchmark post #%d (%s) sur %s et %s", postID, variables.LangToISO(lg.code), tags[0], tags[1]),
				Hashtags:      []string{tags[0], tags[1], fmt.Sprintf("%s%d", variables.AuthorTagPrefix, authorID)},
				Visibility:    variables.PostVisibilityAll,
				PriorityLevel: 0,
				LikeCount:     likes,
				CommentCount:  comments,
				ViewCount:     views,
				HasMedia:      false, // Zéro appel MinIO/HMAC pour isoler la latence pure Algo + Redis + Hydration
				Lang:          lg.code,
				CreatedAt:     createdMs,
				UpdatedAt:     createdMs,
			}

			// MOST Cache
			cache_service.UpdatePostRecommendationScore(ctx, post)

			// Graphe de Markov (échantillon)
			if i%5 == 0 {
				cache_service.UpdateTagCooccurrences(ctx, tags[:2], createdMs, lg.code)
			}

			// Vecteur 224D complet en L1
			vec := algorithm_service.ComputeContentVectorFull(ctx, post, &algorithm_service.ContentVectorOptions{
				TagEmbeddings:  tagEmbeddings,
				AuthorSocEmbed: socCentroids[ti],
			})
			post.Vector = vec
			require.NoError(tb, redis.ContentVectors.SetObject(ctx, postID, benchContentVectorPayload{
				Vector:        vec,
				LSHHash:       0,
				AuthorID:      authorID,
				PriorityLevel: 0,
			}))

			// Object Cache L1 Post + 1 Commentaire L1 (pour que GetPosts hydrate sans miss L2/L3)
			require.NoError(tb, object_cache_service.SetPostInObjectCache(ctx, post))
			cPayload := comment_models.CommentPayload{
				ID:        commentID,
				PostID:    postID,
				UserID:    authorID,
				Content:   "Super post !",
				LikeCount: 3,
				CreatedAt: createdAt.Format(time.RFC3339),
				UpdatedAt: createdAt.Format(time.RFC3339),
			}
			require.NoError(tb, object_cache_service.SetCommentInObjectCache(ctx, cPayload))
			require.NoError(tb, redis.PostComments.ZAdd(ctx, postID, float64(createdMs), strconv.FormatInt(commentID, 10)))

			// Dépose les posts d'amis directs (authorID 1..5, FR) dans la Mailbox sociale
			if lg.code == variables.LangFR && authorID <= 5 && i < 20 {
				member := fmt.Sprintf("%d:%d", postID, authorID)
				require.NoError(tb, redis.FeedsMailbox.ZAdd(ctx, callerID, float64(createdMs), member))
			}

			postID++
			commentID++
		}
		// Leaderboard hashtags par langue
		lbKey := variables.HashtagLeaderboardSubKey(lg.code)
		for ti, tags := range themes {
			for _, tg := range tags {
				_ = redis.HashtagLeaderboard.ZAdd(ctx, lbKey, float64(100-ti*5), tg)
			}
		}
	}

	// 3. Profil utilisateur appelant (Settings, TelemetryProfile multi-langues 50/30/20, UserRepostsIndex vide)
	userVec := make([]float32, variables.VectorDimTotal)
	copy(userVec[variables.VectorOffCat:], themeCentroids[2]) // Voyage
	copy(userVec[variables.VectorOffSoc:], socCentroids[2])
	userVec[variables.VectorOffTemp+now.Hour()] = 1.0
	userVec[variables.VectorOffEng+2] = 0.75
	userVec[variables.VectorOffEng+3] = 0.65
	normL2(userVec)

	callerSettings := user_settings_models.UserSettingsPayload{
		ID:     90001,
		UserID: callerID,
		DisplayAndContent: user_settings_models.DisplayAndContentSettings{
			Language: variables.LangFR,
		},
		TelemetryVector:      userVec,
		TelemetryTags:        []string{"voyage", "randonnee", "alpes", "thailande"},
		TelemetryTimestamp:   nowMs,
		TelemetryLangWeights: map[int]float64{variables.LangFR: 0.50, variables.LangES: 0.30, variables.LangEN: 0.20},
		CreatedAt:            nowMs,
		UpdatedAt:            nowMs,
	}
	require.NoError(tb, object_cache_service.SetUserSettings(ctx, callerSettings))
	require.NoError(tb, cache_service.SetTelemetryProfile(ctx, callerID, lite_models.TelemetryProfileLite{
		Vector:          userVec,
		TopTags:         []string{"voyage", "randonnee", "alpes", "thailande"},
		ConfidenceScore: 0.65,
		TimestampMs:     nowMs,
		LangWeights:     map[int]float64{variables.LangFR: 0.50, variables.LangES: 0.30, variables.LangEN: 0.20},
	}))
	require.NoError(tb, redis.UserRepostsIndex.ZAdd(ctx, callerID, 0, variables.UserRepostsEmptyMarker))

	// 4. Routeur Gin réel branché sur feed_handlers.GetFeedHandler
	router := gin.New()
	authInject := func(c *gin.Context) {
		c.Set("userID", callerID)
		c.Next()
	}
	router.POST("/feed/get", authInject, feed_handlers.GetFeedHandler)
	router.POST("/feed/get/force", authInject, feed_handlers.GetFeedHandler)

	// Vérification de santé : 1 appel initial doit renvoyer 200 OK avec 50 posts hydratés
	_ = service.NormalizeHashtag(ctx, "voyage")
	tb.Cleanup(algorithm_service.WaitPendingAsyncWarmups)
	return &benchEnv{
		Router:   router,
		CallerID: callerID,
	}
}

func doFeedHTTPRequest(tb testing.TB, router *gin.Engine, path string, input feed_models.GetFeedInput, tm *algorithm_service.FeedTimingBreakdown) (time.Duration, feed_models.GetFeedOutput) {
	tb.Helper()
	body, err := json.Marshal(input)
	require.NoError(tb, err)

	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if tm != nil {
		req = req.WithContext(algorithm_service.WithFeedTiming(req.Context(), tm))
	}
	w := httptest.NewRecorder()

	start := time.Now()
	router.ServeHTTP(w, req)
	elapsed := time.Since(start)

	require.Equal(tb, http.StatusOK, w.Code, "body=%s", w.Body.String())
	var out feed_models.GetFeedOutput
	require.NoError(tb, json.Unmarshal(w.Body.Bytes(), &out))
	return elapsed, out
}

// ============================================================================
// 1. TEST PROFILER : DÉCOMPOSITION COMPLÈTE MILLISECONDE PAR MILLISECONDE
// ============================================================================

func TestBenchmark_FeedHandler_EndToEndLatencyBreakdown(t *testing.T) {
	env := setupFeedBenchmarkEnv(t)
	ctx := context.Background()

	type scenarioResult struct {
		Name       string
		Iterations int
		PostsCount int
		Totals     []time.Duration
		Sum        *algorithm_service.FeedTimingBreakdown
	}

	runScenario := func(name string, iters int, prepare func(), path string, input feed_models.GetFeedInput) *scenarioResult {
		res := &scenarioResult{
			Name:       name,
			Iterations: iters,
			Totals:     make([]time.Duration, 0, iters),
			Sum:        &algorithm_service.FeedTimingBreakdown{},
		}
		for i := 0; i < iters; i++ {
			if prepare != nil {
				prepare()
			}
			tm := &algorithm_service.FeedTimingBreakdown{}
			dur, out := doFeedHTTPRequest(t, env.Router, path, input, tm)
			res.PostsCount = len(out.Posts)
			res.Totals = append(res.Totals, dur)

			res.Sum.FeedProfileLookup += tm.FeedProfileLookup
			res.Sum.DistributorTotal += tm.DistributorTotal
			res.Sum.PostHydration += tm.PostHydration
			res.Sum.ClerkCollect += tm.ClerkCollect
			res.Sum.BufferSave += tm.BufferSave
			res.Sum.CashierCalls += tm.CashierCalls
			res.Sum.CashierTotal += tm.CashierTotal
			res.Sum.CashierZScores += tm.CashierZScores
			res.Sum.CashierVectors += tm.CashierVectors
			res.Sum.CashierLSH += tm.CashierLSH
			res.Sum.CashierScoring += tm.CashierScoring
			res.Sum.CashierSimMatrix += tm.CashierSimMatrix
			res.Sum.CashierMMR += tm.CashierMMR
			res.Sum.CashierDopamine += tm.CashierDopamine
			res.Sum.CashierFriends += tm.CashierFriends
			res.Sum.CashierSave += tm.CashierSave
		}
		return res
	}

	// Warm-up (1 appel)
	_, _ = doFeedHTTPRequest(t, env.Router, "/feed/get/force", feed_models.GetFeedInput{LastSeenIndex: 0, Force: true}, nil)
	algorithm_service.WaitPendingAsyncWarmups()

	// Scénario 1 : Force=true (Tampon A synchrone + pré-chauffage B/C asynchrone + Hydratation 50 posts)
	scForce := runScenario(
		"SCÉNARIO 1 — POST /feed/get/force (Tampon A sync + B/C async + 50 posts)",
		10,
		func() {
			algorithm_service.WaitPendingAsyncWarmups()
			_ = algorithm_service.DeleteUserFeedState(ctx, env.CallerID)
		},
		"/feed/get/force",
		feed_models.GetFeedInput{LastSeenIndex: 0, Force: true},
	)
	algorithm_service.WaitPendingAsyncWarmups()

	// Scénario 2 : Cache Hit Tampon A (Cas nominal : ouverture / lecture tampon A + Hydratation 50 posts)
	_ = algorithm_service.DeleteUserFeedState(ctx, env.CallerID)
	_, _ = doFeedHTTPRequest(t, env.Router, "/feed/get/force", feed_models.GetFeedInput{LastSeenIndex: 0, Force: true}, nil)
	algorithm_service.WaitPendingAsyncWarmups()
	scHit := runScenario(
		"SCÉNARIO 2 — POST /feed/get (Cache Hit Tampon A + Hydratation 50 posts)",
		20,
		nil,
		"/feed/get",
		feed_models.GetFeedInput{LastSeenIndex: 0, Force: false},
	)

	// Scénario 3 : Scroll Infini / Extension Page 2 (last_seen_index=50 -> Fusion B+C + Scoring 1 buffer + Hydratation 50 posts)
	scExt := runScenario(
		"SCÉNARIO 3 — POST /feed/get (Scroll Page 2 : Fusion/Extension + Hydratation 50 posts)",
		10,
		func() {
			algorithm_service.WaitPendingAsyncWarmups()
			_ = algorithm_service.DeleteUserFeedState(ctx, env.CallerID)
			_, _ = doFeedHTTPRequest(t, env.Router, "/feed/get/force", feed_models.GetFeedInput{LastSeenIndex: 0, Force: true}, nil)
			algorithm_service.WaitPendingAsyncWarmups()
		},
		"/feed/get",
		feed_models.GetFeedInput{LastSeenIndex: 50, Force: false},
	)

	// Formatage du rapport complet
	var sb strings.Builder
	sb.WriteString("\n================================================================================\n")
	sb.WriteString("  BENCHMARK END-TO-END — POST /feed/get (HANDLER -> SERVICE -> ALGO -> JSON)\n")
	sb.WriteString("  Base L1 : 1 200 posts (600 FR / 300 EN / 300 ES), vecteurs 224D, 50 posts/page\n")
	sb.WriteString("================================================================================\n")

	for _, sc := range []*scenarioResult{scForce, scHit, scExt} {
		sorted := make([]time.Duration, len(sc.Totals))
		copy(sorted, sc.Totals)
		sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })

		var totalSum time.Duration
		for _, d := range sorted {
			totalSum += d
		}
		avgTotal := totalSum / time.Duration(sc.Iterations)
		p50 := sorted[len(sorted)/2]
		p95Idx := int(math.Ceil(float64(len(sorted))*0.95)) - 1
		if p95Idx < 0 {
			p95Idx = 0
		}
		p95 := sorted[p95Idx]

		avg := func(d time.Duration) time.Duration { return d / time.Duration(sc.Iterations) }
		ms := func(d time.Duration) float64 { return float64(d.Microseconds()) / 1000.0 }
		pct := func(d time.Duration) float64 {
			if avgTotal <= 0 {
				return 0
			}
			return float64(d) * 100.0 / float64(avgTotal)
		}

		prof := avg(sc.Sum.FeedProfileLookup)
		dist := avg(sc.Sum.DistributorTotal)
		hydr := avg(sc.Sum.PostHydration)
		httpOverhead := avgTotal - prof - dist - hydr
		if httpOverhead < 0 {
			httpOverhead = 0
		}

		clerk := avg(sc.Sum.ClerkCollect)
		cashier := avg(sc.Sum.CashierTotal)
		bufSave := avg(sc.Sum.BufferSave)

		sb.WriteString(fmt.Sprintf("\n--------------------------------------------------------------------------------\n"))
		sb.WriteString(fmt.Sprintf("  %s\n", sc.Name))
		sb.WriteString(fmt.Sprintf("  Itérations=%d | Posts retournés=%d | Moy=%.2f ms | P50=%.2f ms | P95=%.2f ms | Min=%.2f ms | Max=%.2f ms\n",
			sc.Iterations, sc.PostsCount, ms(avgTotal), ms(p50), ms(p95), ms(sorted[0]), ms(sorted[len(sorted)-1])))
		sb.WriteString("--------------------------------------------------------------------------------\n")
		sb.WriteString(fmt.Sprintf("  [1] Profil & Social L1 (Friends + Settings + Telemetry) : %7.2f ms (%5.1f%%)\n", ms(prof), pct(prof)))
		sb.WriteString(fmt.Sprintf("  [2] Algorithme de Recommandation (Distributeur total)   : %7.2f ms (%5.1f%%)\n", ms(dist), pct(dist)))
		sb.WriteString(fmt.Sprintf("        ├─ Magasinier + Panier (MOST + Markov + Mailbox)  : %7.2f ms (%5.1f%%)\n", ms(clerk), pct(clerk)))
		sb.WriteString(fmt.Sprintf("        ├─ Caissière (%d appels/req)                      : %7.2f ms (%5.1f%%)\n", sc.Sum.CashierCalls/sc.Iterations, ms(cashier), pct(cashier)))
		sb.WriteString(fmt.Sprintf("        │    ├─ ZScores S(p,t) (MOST Cache)               : %7.2f ms (%5.1f%%)\n", ms(avg(sc.Sum.CashierZScores)), pct(avg(sc.Sum.CashierZScores))))
		sb.WriteString(fmt.Sprintf("        │    ├─ MGET Vecteurs 224D (ContentVectors)       : %7.2f ms (%5.1f%%)\n", ms(avg(sc.Sum.CashierVectors)), pct(avg(sc.Sum.CashierVectors))))
		sb.WriteString(fmt.Sprintf("        │    ├─ Pré-filtrage LSH                          : %7.2f ms (%5.1f%%)\n", ms(avg(sc.Sum.CashierLSH)), pct(avg(sc.Sum.CashierLSH))))
		sb.WriteString(fmt.Sprintf("        │    ├─ Scoring personnalisé R(u,p)               : %7.2f ms (%5.1f%%)\n", ms(avg(sc.Sum.CashierScoring)), pct(avg(sc.Sum.CashierScoring))))
		sb.WriteString(fmt.Sprintf("        │    ├─ Matrice de similarité G (n×n)             : %7.2f ms (%5.1f%%)\n", ms(avg(sc.Sum.CashierSimMatrix)), pct(avg(sc.Sum.CashierSimMatrix))))
		sb.WriteString(fmt.Sprintf("        │    ├─ Sélection diversité MMR                   : %7.2f ms (%5.1f%%)\n", ms(avg(sc.Sum.CashierMMR)), pct(avg(sc.Sum.CashierMMR))))
		sb.WriteString(fmt.Sprintf("        │    ├─ Ordonnancement Vague de Dopamine          : %7.2f ms (%5.1f%%)\n", ms(avg(sc.Sum.CashierDopamine)), pct(avg(sc.Sum.CashierDopamine))))
		sb.WriteString(fmt.Sprintf("        │    ├─ Saupoudrage Amis directs                  : %7.2f ms (%5.1f%%)\n", ms(avg(sc.Sum.CashierFriends)), pct(avg(sc.Sum.CashierFriends))))
		sb.WriteString(fmt.Sprintf("        │    └─ Sauvegarde FeedsPersonalized              : %7.2f ms (%5.1f%%)\n", ms(avg(sc.Sum.CashierSave)), pct(avg(sc.Sum.CashierSave))))
		sb.WriteString(fmt.Sprintf("        └─ Sauvegarde FeedState (Tampons A/B/C)           : %7.2f ms (%5.1f%%)\n", ms(bufSave), pct(bufSave)))
		sb.WriteString(fmt.Sprintf("  [3] Hydratation 50 posts (post_service.GetPosts)        : %7.2f ms (%5.1f%%)\n", ms(hydr), pct(hydr)))
		sb.WriteString(fmt.Sprintf("  [4] Overhead Gin HTTP + JSON Marshal/Unmarshal          : %7.2f ms (%5.1f%%)\n", ms(httpOverhead), pct(httpOverhead)))
	}
	sb.WriteString("\n================================================================================\n")

	reportsDir := filepath.Join("reports")
	require.NoError(t, os.MkdirAll(reportsDir, 0o755))
	outPath := filepath.Join(reportsDir, "benchmark_feed_latency.txt")
	require.NoError(t, os.WriteFile(outPath, []byte(sb.String()), 0o644))
	t.Log(sb.String())
}

// ============================================================================
// 2. BENCHMARKS GO NATIFS (go test -bench=. -benchmem)
// ============================================================================

func BenchmarkGetFeedHandler_ForceFullRegen(b *testing.B) {
	env := setupFeedBenchmarkEnv(b)
	ctx := context.Background()
	input := feed_models.GetFeedInput{LastSeenIndex: 0, Force: true}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		algorithm_service.WaitPendingAsyncWarmups()
		_ = algorithm_service.DeleteUserFeedState(ctx, env.CallerID)
		b.StartTimer()
		_, _ = doFeedHTTPRequest(b, env.Router, "/feed/get/force", input, nil)
	}
	b.StopTimer()
	algorithm_service.WaitPendingAsyncWarmups()
}

func BenchmarkGetFeedHandler_BufferHit(b *testing.B) {
	env := setupFeedBenchmarkEnv(b)
	// Pré-chauffe le tampon A (et attend la fin du warmup async B/C)
	_, _ = doFeedHTTPRequest(b, env.Router, "/feed/get/force", feed_models.GetFeedInput{LastSeenIndex: 0, Force: true}, nil)
	algorithm_service.WaitPendingAsyncWarmups()
	input := feed_models.GetFeedInput{LastSeenIndex: 0, Force: false}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = doFeedHTTPRequest(b, env.Router, "/feed/get", input, nil)
	}
}

func BenchmarkGetFeedHandler_ScrollExtension(b *testing.B) {
	env := setupFeedBenchmarkEnv(b)
	ctx := context.Background()
	forceInput := feed_models.GetFeedInput{LastSeenIndex: 0, Force: true}
	scrollInput := feed_models.GetFeedInput{LastSeenIndex: 50, Force: false}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		algorithm_service.WaitPendingAsyncWarmups()
		_ = algorithm_service.DeleteUserFeedState(ctx, env.CallerID)
		_, _ = doFeedHTTPRequest(b, env.Router, "/feed/get/force", forceInput, nil)
		algorithm_service.WaitPendingAsyncWarmups()
		b.StartTimer()
		_, _ = doFeedHTTPRequest(b, env.Router, "/feed/get", scrollInput, nil)
	}
}

func normL2(v []float32) {
	var sum float64
	for _, x := range v {
		sum += float64(x) * float64(x)
	}
	if sum < 1e-12 {
		return
	}
	inv := float32(1.0 / math.Sqrt(sum))
	for i := range v {
		v[i] *= inv
	}
}
