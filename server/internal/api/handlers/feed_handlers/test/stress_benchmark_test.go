package feed_handler_benchmark_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/feed_handlers"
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

const stressFeedPoolSize = 250

func seedFeedPrereqsFromDataset(tb testing.TB, ctx context.Context, ds *test.StressDataset, posts []post_models.PostPayload, seedPostObjects bool) {
	tb.Helper()
	callerID := ds.PrimaryUserID
	callerIDStr := strconv.FormatInt(callerID, 10)

	ds.SeedUsersL1(tb, ctx, stressFeedPoolSize)
	for i := 0; i < stressFeedPoolSize && i < len(ds.Users); i++ {
		uid := ds.Users[i].Lite.ID
		if uid == callerID {
			continue
		}
		if i <= 5 {
			require.NoError(tb, cache_service.UpdateRelationState(ctx, uid, callerID, variables.RelationStateFriend, ds.NowMs))
		} else {
			require.NoError(tb, redis.SpeedRelations.HSet(ctx, uid, callerIDStr, variables.RelationStateNone))
		}
	}

	for i, p := range posts {
		cache_service.UpdatePostRecommendationScore(ctx, p)
		if i%5 == 0 && len(p.Hashtags) >= 2 {
			cache_service.UpdateTagCooccurrences(ctx, p.Hashtags[:2], p.CreatedAt, p.Lang)
		}
		vec := ds.Users[i%len(ds.Users)].Vector224D
		require.NoError(tb, redis.ContentVectors.SetPrimitive(ctx, p.ID, algorithm_service.EncodeContentVectorBinaryRaw(p.UserID, 0, 0, vec)))
		if seedPostObjects {
			require.NoError(tb, object_cache_service.SetPostInObjectCache(ctx, p))
		}
	}

	for _, lang := range []int{variables.LangFR, variables.LangEN, variables.LangES, variables.LangDE} {
		lbKey := variables.HashtagLeaderboardSubKey(lang)
		for idx, tag := range []string{"voyage", "alpes", "tech", "golang", "cuisine", "sport"} {
			_ = redis.HashtagLeaderboard.ZAdd(ctx, lbKey, float64(100-idx*5), tag)
		}
	}

	userVec := ds.Users[0].Vector224D
	callerSettings := user_settings_models.UserSettingsPayload{
		ID:                   callerID,
		UserID:               callerID,
		DisplayAndContent:    user_settings_models.DisplayAndContentSettings{Language: variables.LangFR},
		TelemetryVector:      userVec,
		TelemetryTags:        []string{"voyage", "alpes", "tech", "golang"},
		TelemetryTimestamp:   ds.NowMs,
		TelemetryLangWeights: map[int]float64{variables.LangFR: 0.50, variables.LangEN: 0.30, variables.LangES: 0.20},
		CreatedAt:            ds.NowMs,
		UpdatedAt:            ds.NowMs,
	}
	require.NoError(tb, object_cache_service.SetUserSettings(ctx, callerSettings))
	require.NoError(tb, cache_service.SetTelemetryProfile(ctx, callerID, lite_models.TelemetryProfileLite{
		Vector:          userVec,
		TopTags:         []string{"voyage", "alpes", "tech", "golang"},
		ConfidenceScore: 0.65,
		TimestampMs:     ds.NowMs,
		LangWeights:     map[int]float64{variables.LangFR: 0.50, variables.LangEN: 0.30, variables.LangES: 0.20},
	}))
	require.NoError(tb, redis.UserRepostsIndex.ZAdd(ctx, callerID, 0, variables.UserRepostsEmptyMarker))
	_ = service.NormalizeHashtag(ctx, "voyage")
}

func runFeedStressScenario(b *testing.B, mode, path string, input feed_models.GetFeedInput, warmupBuffer bool) {
	b.Helper()
	gin.SetMode(gin.TestMode)
	env := test.SetupRealBenchEnvTB(b)
	ctx := context.Background()
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	for i := 0; i < len(ds.Posts); i++ {
		ds.Posts[i].HasMedia = false
		ds.Posts[i].MediaIDs = nil
		ds.Posts[i].CommentCount = 0
	}
	env.SeedRealDataset(b, ctx, ds)

	posts := ds.Posts[:stressFeedPoolSize]

	router := gin.New()
	authInject := func(c *gin.Context) {
		c.Set("userID", ds.PrimaryUserID)
		c.Next()
	}
	router.POST("/feed/get", authInject, feed_handlers.GetFeedHandler)
	router.POST("/feed/get/force", authInject, feed_handlers.GetFeedHandler)
	b.Cleanup(algorithm_service.WaitPendingAsyncWarmups)

	switch mode {
	case test.StressModeRedis:
		seedFeedPrereqsFromDataset(b, ctx, ds, posts, true)
	case test.StressModePostgres:
		require.NoError(b, env.CleanMongo(ctx))
	}

	forcePayload, err := json.Marshal(feed_models.GetFeedInput{Force: true, LastSeenIndex: 0})
	require.NoError(b, err)
	payload, err := json.Marshal(input)
	require.NoError(b, err)

	if mode == test.StressModeRedis && warmupBuffer {
		req := httptest.NewRequest(http.MethodPost, "/feed/get/force", bytes.NewReader(forcePayload))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		require.Equal(b, http.StatusOK, w.Code, "warmup failed: %s", w.Body.String())
		algorithm_service.WaitPendingAsyncWarmups()
	}

	restorePrereqs := func() {
		algorithm_service.WaitPendingAsyncWarmups()
		seedFeedPrereqsFromDataset(b, ctx, ds, posts, false)
		if warmupBuffer {
			req := httptest.NewRequest(http.MethodPost, "/feed/get/force", bytes.NewReader(forcePayload))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)
			require.Equal(b, http.StatusOK, w.Code, "warmup failed: %s", w.Body.String())
			algorithm_service.WaitPendingAsyncWarmups()
			for _, p := range posts {
				_ = object_cache_service.DeletePostFromObjectCache(ctx, p.ID)
			}
		}
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if mode == test.StressModeRedis {
			if input.Force || input.LastSeenIndex > 0 {
				b.StopTimer()
				algorithm_service.WaitPendingAsyncWarmups()
				_ = algorithm_service.DeleteUserFeedState(ctx, ds.PrimaryUserID)
				if warmupBuffer {
					req := httptest.NewRequest(http.MethodPost, "/feed/get/force", bytes.NewReader(forcePayload))
					req.Header.Set("Content-Type", "application/json")
					router.ServeHTTP(httptest.NewRecorder(), req)
					algorithm_service.WaitPendingAsyncWarmups()
				}
				b.StartTimer()
			}
		} else {
			test.ResetL1ForFallback(b, mode, restorePrereqs)
		}

		req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("mode=%s expected 200, got %d: %s", mode, w.Code, w.Body.String())
		}
	}
	b.StopTimer()
	algorithm_service.WaitPendingAsyncWarmups()
}

func BenchmarkStressGetFeedForce_Redis(b *testing.B) {
	runFeedStressScenario(b, test.StressModeRedis, "/feed/get/force", feed_models.GetFeedInput{Force: true, LastSeenIndex: 0}, false)
}
func BenchmarkStressGetFeedForce_Mongo(b *testing.B) {
	runFeedStressScenario(b, test.StressModeMongo, "/feed/get/force", feed_models.GetFeedInput{Force: true, LastSeenIndex: 0}, false)
}
func BenchmarkStressGetFeedForce_Postgres(b *testing.B) {
	runFeedStressScenario(b, test.StressModePostgres, "/feed/get/force", feed_models.GetFeedInput{Force: true, LastSeenIndex: 0}, false)
}

func BenchmarkStressGetFeedBufferHit_Redis(b *testing.B) {
	runFeedStressScenario(b, test.StressModeRedis, "/feed/get", feed_models.GetFeedInput{Force: false, LastSeenIndex: 0}, true)
}
func BenchmarkStressGetFeedBufferHit_Mongo(b *testing.B) {
	runFeedStressScenario(b, test.StressModeMongo, "/feed/get", feed_models.GetFeedInput{Force: false, LastSeenIndex: 0}, true)
}
func BenchmarkStressGetFeedBufferHit_Postgres(b *testing.B) {
	runFeedStressScenario(b, test.StressModePostgres, "/feed/get", feed_models.GetFeedInput{Force: false, LastSeenIndex: 0}, true)
}

func BenchmarkStressGetFeedScroll_Redis(b *testing.B) {
	runFeedStressScenario(b, test.StressModeRedis, "/feed/get", feed_models.GetFeedInput{Force: false, LastSeenIndex: 50}, true)
}
func BenchmarkStressGetFeedScroll_Mongo(b *testing.B) {
	runFeedStressScenario(b, test.StressModeMongo, "/feed/get", feed_models.GetFeedInput{Force: false, LastSeenIndex: 50}, true)
}
func BenchmarkStressGetFeedScroll_Postgres(b *testing.B) {
	runFeedStressScenario(b, test.StressModePostgres, "/feed/get", feed_models.GetFeedInput{Force: false, LastSeenIndex: 50}, true)
}

func stressFeedBenchmarks() []test.StressBenchEntry {
	vol := fmt.Sprintf("%d feed-pool", stressFeedPoolSize)
	return []test.StressBenchEntry{
		{Name: "BenchmarkStressGetFeedForce_Redis", Route: "POST /feed/get/force", Mode: test.StressModeRedis, Volume: vol, Fn: BenchmarkStressGetFeedForce_Redis},
		{Name: "BenchmarkStressGetFeedForce_Mongo", Route: "POST /feed/get/force", Mode: test.StressModeMongo, Volume: vol, Fn: BenchmarkStressGetFeedForce_Mongo},
		{Name: "BenchmarkStressGetFeedForce_Postgres", Route: "POST /feed/get/force", Mode: test.StressModePostgres, Volume: vol, Fn: BenchmarkStressGetFeedForce_Postgres},

		{Name: "BenchmarkStressGetFeedBufferHit_Redis", Route: "POST /feed/get", Mode: test.StressModeRedis, Volume: vol, Fn: BenchmarkStressGetFeedBufferHit_Redis},
		{Name: "BenchmarkStressGetFeedBufferHit_Mongo", Route: "POST /feed/get", Mode: test.StressModeMongo, Volume: vol, Fn: BenchmarkStressGetFeedBufferHit_Mongo},
		{Name: "BenchmarkStressGetFeedBufferHit_Postgres", Route: "POST /feed/get", Mode: test.StressModePostgres, Volume: vol, Fn: BenchmarkStressGetFeedBufferHit_Postgres},

		{Name: "BenchmarkStressGetFeedScroll_Redis", Route: "POST /feed/get (scroll)", Mode: test.StressModeRedis, Volume: vol, Fn: BenchmarkStressGetFeedScroll_Redis},
		{Name: "BenchmarkStressGetFeedScroll_Mongo", Route: "POST /feed/get (scroll)", Mode: test.StressModeMongo, Volume: vol, Fn: BenchmarkStressGetFeedScroll_Mongo},
		{Name: "BenchmarkStressGetFeedScroll_Postgres", Route: "POST /feed/get (scroll)", Mode: test.StressModePostgres, Volume: vol, Fn: BenchmarkStressGetFeedScroll_Postgres},
	}
}
