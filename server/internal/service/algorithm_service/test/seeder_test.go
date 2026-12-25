package algorithm_simulation_test

import (
	"context"
	"fmt"
	"math/rand"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/algorithm_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/stretchr/testify/require"
)

// ############################################################################
// # SEEDER REDIS IN-MEMORY HAUTE PERFORMANCE (30 000+ POSTS — SHARDÉ PAR AUTEUR)
// ############################################################################

type vectorMode int

const (
	vectorModeProdCurrent vectorMode = iota // Appelle directement algorithm_service.StoreContentVector (options = nil)
	vectorModeFull224D                      // Appelle algorithm_service.ComputeContentVectorFull avec TagEmbeddings + AuthorSocEmbed
)

type simContentVectorPayload struct {
	Vector        []float32 `json:"v"`
	LSHHash       uint32    `json:"lsh"`
	AuthorID      int64     `json:"author_id"`
	PriorityLevel int       `json:"priority"`
}

type simLSHEngine struct {
	projectionMatrix []float32
	hashBits         int
	vectorDimension  int
}

func newSimLSHEngine() *simLSHEngine {
	bits := variables.TDDLSHBits
	dim := variables.VectorDimTotal
	rng := rand.New(rand.NewSource(variables.TDDLSHSeed))
	mat := make([]float32, bits*dim)
	for i := range mat {
		mat[i] = float32(rng.NormFloat64())
	}
	return &simLSHEngine{
		projectionMatrix: mat,
		hashBits:         bits,
		vectorDimension:  dim,
	}
}

func (e *simLSHEngine) computeHash(vec []float32) uint32 {
	if len(vec) < e.vectorDimension {
		return 0
	}
	var h uint32
	for b := 0; b < e.hashBits; b++ {
		base := b * e.vectorDimension
		var dot float32
		row := e.projectionMatrix[base : base+e.vectorDimension]
		for j, w := range row {
			dot += w * vec[j]
		}
		if dot > 0 {
			h |= 1 << uint(b)
		}
	}
	return h
}

type seededEnvironment struct {
	Dataset        *simDataset
	VectorMode     vectorMode
	GlobalScores   map[int64]float64
	ContentVectors map[int64][]float32
	HashtagTrends  map[string]float64
	TagToTheme     map[string]string
}

// seedSimulationEnvironment initialise un FakeRedis propre en mémoire et peuple
// les 30 000+ posts (10 000+ par langue) en parallèle par shard d'auteur (ordre chronologique préservé).
func seedSimulationEnvironment(t *testing.T, ctx context.Context, ds *simDataset, mode vectorMode) *seededEnvironment {
	t.Helper()

	_ = test.SetupTestRedis(t)

	tagToTheme := make(map[string]string)
	for _, th := range ds.Themes {
		for _, tg := range th.Tags {
			tagToTheme[tg] = th.Name
		}
	}

	env := &seededEnvironment{
		Dataset:        ds,
		VectorMode:     mode,
		GlobalScores:   make(map[int64]float64, len(ds.Posts)),
		ContentVectors: make(map[int64][]float32, len(ds.Posts)),
		HashtagTrends:  make(map[string]float64),
		TagToTheme:     tagToTheme,
	}

	const numWorkers = 8

	// 1. Injection parallèle des auteurs dans UsersLite
	authorList := make([]simAuthor, 0, len(ds.Authors))
	for _, a := range ds.Authors {
		authorList = append(authorList, a)
	}
	var authorWg sync.WaitGroup
	authorChunk := (len(authorList) + numWorkers - 1) / numWorkers
	for w := 0; w < numWorkers; w++ {
		start := w * authorChunk
		if start >= len(authorList) {
			break
		}
		end := start + authorChunk
		if end > len(authorList) {
			end = len(authorList)
		}
		authorWg.Add(1)
		go func(slice []simAuthor) {
			defer authorWg.Done()
			for _, a := range slice {
				_ = cache_service.UpdateUserLiteInSpeedCache(ctx, buildUserLite(a))
			}
		}(authorList[start:end])
	}
	authorWg.Wait()

	// 2. Partitionnement des posts par authorID % numWorkers, triés chronologiquement dans chaque shard
	//    (garantit le respect strict de la fenêtre 24h anti-flood par auteur tout en parallélisant ×8)
	shards := make([][]simPost, numWorkers)
	for _, sp := range ds.Posts {
		idx := int(sp.Payload.UserID % numWorkers)
		if idx < 0 {
			idx = -idx
		}
		shards[idx] = append(shards[idx], sp)
	}
	for s := range shards {
		sort.Slice(shards[s], func(i, j int) bool {
			if shards[s][i].Payload.CreatedAt == shards[s][j].Payload.CreatedAt {
				return shards[s][i].Payload.ID < shards[s][j].Payload.ID
			}
			return shards[s][i].Payload.CreatedAt < shards[s][j].Payload.CreatedAt
		})
	}

	lsh := newSimLSHEngine()
	var vecMu sync.Mutex
	var postWg sync.WaitGroup

	for w := 0; w < numWorkers; w++ {
		postWg.Add(1)
		go func(workerIdx int, shard []simPost) {
			defer postWg.Done()
			localVecs := make(map[int64][]float32, len(shard))

			for i, sp := range shard {
				post := sp.Payload

				// A. Alimentation du MOST Cache (UpdatePostRecommendationScore + strict:likes/views sur les viraux)
				if sp.Archetype == "mega_viral_fresh" || sp.Archetype == "viral_recent" {
					cache_service.EvaluatePostAfterLike(ctx, post)
				} else {
					cache_service.UpdatePostRecommendationScore(ctx, post)
				}

				// B. Graphe Sémantique de Markov (échantillon déterministe 1/8 = ~3 800 posts sur FR/EN/ES,
				//    largement suffisant pour faire converger toutes les arêtes de co-occurrences)
				if i%8 == 0 && sp.Author.TrustScore >= variables.TrustThresholdStandard {
					semanticTags := extractSemanticTags(post.Hashtags)
					if len(semanticTags) >= 2 {
						cache_service.UpdateTagCooccurrences(ctx, semanticTags, post.CreatedAt, post.Lang)
					}
				}

				// C. Vectorisation serveur du contenu (ĉ_p ∈ R^224) + indexation LSH
				switch mode {
				case vectorModeProdCurrent:
					algorithm_service.StoreContentVector(ctx, post)
					localVecs[post.ID] = algorithm_service.ComputeContentVectorFull(ctx, post, nil)
				case vectorModeFull224D:
					vecOpts := &algorithm_service.ContentVectorOptions{
						TagEmbeddings:  ds.TagEmbeddings,
						AuthorSocEmbed: sp.Author.SocEmbed,
					}
					fullVec := algorithm_service.ComputeContentVectorFull(ctx, post, vecOpts)
					h := lsh.computeHash(fullVec)
					payload := simContentVectorPayload{
						Vector:        fullVec,
						LSHHash:       h,
						AuthorID:      post.UserID,
						PriorityLevel: post.PriorityLevel,
					}
					_ = redis.ContentVectors.SetObject(ctx, post.ID, payload)
					_ = redis.LSHBuckets.SAdd(ctx, h, strconv.FormatInt(post.ID, 10))
					localVecs[post.ID] = fullVec
				}
			}

			vecMu.Lock()
			for pid, v := range localVecs {
				env.ContentVectors[pid] = v
			}
			vecMu.Unlock()
		}(w, shards[w])
	}
	postWg.Wait()

	// 3. Lecture batchée des GlobalScores S(p,t) stockés dans TrendGlobalDaily par (lang, dateStr)
	type bucketKey struct {
		lang    int
		dateStr string
	}
	postsByBucket := make(map[bucketKey][]simPost)
	for _, sp := range ds.Posts {
		bk := bucketKey{
			lang:    sp.Payload.Lang,
			dateStr: domain.MillisToTime(sp.Payload.CreatedAt).UTC().Format("20060102"),
		}
		postsByBucket[bk] = append(postsByBucket[bk], sp)
	}

	tagPostScoresByLang := make(map[int]map[string]map[int64]float64)
	tagPostAgesByLang := make(map[int]map[string]map[int64]float64)

	const zscoreChunk = 500
	for bk, list := range postsByBucket {
		subKey := variables.TrendGlobalDailySubKey(bk.lang, bk.dateStr)
		for start := 0; start < len(list); start += zscoreChunk {
			end := start + zscoreChunk
			if end > len(list) {
				end = len(list)
			}
			batch := list[start:end]
			members := make([]string, len(batch))
			for i, sp := range batch {
				members[i] = strconv.FormatInt(sp.Payload.ID, 10)
			}
			scores, err := redis.TrendGlobalDaily.ZScores(ctx, subKey, members)
			if err != nil {
				continue
			}
			for i, sp := range batch {
				sc := scores[i]
				if sc == 0 && sp.AgeHours <= variables.TrendGlobalHourlyTTL.Hours() && redis.TrendGlobalHourly.IsReady() {
					hourStr := domain.MillisToTime(sp.Payload.CreatedAt).UTC().Format("2006010215")
					if hScore, errH := redis.TrendGlobalHourly.ZScore(ctx, variables.TrendGlobalHourlySubKey(bk.lang, hourStr), members[i]); errH == nil && hScore > 0 {
						sc = hScore
					}
				}
				env.GlobalScores[sp.Payload.ID] = sc
				if sc > 0 {
					ageSec := sp.AgeHours * 3600.0
					if tagPostScoresByLang[bk.lang] == nil {
						tagPostScoresByLang[bk.lang] = make(map[string]map[int64]float64)
						tagPostAgesByLang[bk.lang] = make(map[string]map[int64]float64)
					}
					for _, rawTag := range append(extractSemanticTags(sp.Payload.Hashtags), extractSemanticTags(sp.Payload.IndirectHashtags)...) {
						if tagPostScoresByLang[bk.lang][rawTag] == nil {
							tagPostScoresByLang[bk.lang][rawTag] = make(map[int64]float64)
							tagPostAgesByLang[bk.lang][rawTag] = make(map[int64]float64)
						}
						tagPostScoresByLang[bk.lang][rawTag][sp.Payload.ID] = sc
						tagPostAgesByLang[bk.lang][rawTag][sp.Payload.ID] = ageSec
					}
				}
			}
		}
	}

	// 4. Peuplement du Leaderboard des Hashtags pour chaque langue (FR, EN, ES)
	for langCode, tagScores := range tagPostScoresByLang {
		lbSubKey := variables.HashtagLeaderboardSubKey(langCode)
		for tag, scoresMap := range tagScores {
			trendScore := service.ComputeHashtagTrendScore(scoresMap, tagPostAgesByLang[langCode][tag])
			if trendScore > 0 {
				if langCode == variables.LangFR {
					env.HashtagTrends[tag] = trendScore
				}
				require.NoError(t, redis.HashtagLeaderboard.ZAdd(ctx, lbSubKey, trendScore, tag))
			}
		}
	}

	// 5. Peuplement des 10 Personas (Télémétrie + LangWeights, Mailbox Sociale, Relations Following/Friends)
	nowMs := ds.ReferenceTime.UnixMilli()
	for _, p := range ds.Personas {
		require.NoError(t, cache_service.SetTelemetryProfile(ctx, p.ID, lite_models.TelemetryProfileLite{
			Vector:          p.UserVec,
			TopTags:         p.TopTags,
			ConfidenceScore: p.ConfidenceScore,
			TimestampMs:     nowMs,
			LangWeights:     p.LangWeights,
		}))

		for friendID := range p.FriendIDs {
			require.NoError(t, cache_service.UpdateRelationState(ctx, friendID, p.ID, variables.RelationStateFriend, nowMs))
		}
		for _, vipID := range p.FollowedVIPIDs {
			require.NoError(t, cache_service.UpdateRelationState(ctx, vipID, p.ID, variables.RelationStateFollow, nowMs))
		}

		for _, entry := range p.MailboxPosts {
			member := fmt.Sprintf("%d:%d", entry.PostID, entry.AuthorID)
			require.NoError(t, redis.FeedsMailbox.ZAdd(ctx, p.ID, float64(entry.Timestamp), member))
		}
	}

	return env
}

func extractSemanticTags(tags []string) []string {
	out := make([]string, 0, len(tags))
	for _, t := range tags {
		if strings.HasPrefix(t, variables.AuthorTagPrefix) || strings.HasPrefix(t, variables.VIPRepostTagPrefix) {
			continue
		}
		out = append(out, t)
	}
	return out
}
