package search_handlers_benchmark_test

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/search_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/post_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/user_settings_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

const (
	benchUsersCount       = 10_000
	benchCommunitiesCount = 1_000
	benchTagsCount        = 10_000
	benchPostsCount       = 10_000
)

var (
	firstNames = [...]string{
		"alice", "alex", "lucas", "emma", "leo", "chloe", "hugo", "lea", "nathan", "manon",
		"arthur", "camille", "louis", "jade", "jules", "louise", "gabriel", "anna", "adam", "lina",
	}
	lastNames = [...]string{
		"martin", "bernard", "thomas", "petit", "robert", "richard", "durand", "dubois", "moreau", "laurent",
		"simon", "michel", "lefebvre", "leroy", "roux", "david", "bertrand", "morel", "fournier", "girard",
	}
	tagTopics = [...]string{
		"go", "golang", "gopher", "graphql", "rust", "tech", "design", "music", "photo", "travel",
		"sport", "dev", "ai", "cloud", "linux", "docker", "news", "food", "art", "gaming",
	}
	commPrefixes = [...]string{
		"alice", "alpha", "dev", "golang", "music", "travel", "design", "photo", "tech", "gaming",
	}
)

func newSearchBenchRouter(traceID string) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("trace_id", traceID)
		c.Set("userID", int64(42))
		c.Next()
	})
	r.POST("/search/autocomplete/tags", search_handlers.AutocompleteTagHandler)
	r.POST("/search/autocomplete/text", search_handlers.AutocompleteTextHandler)
	r.POST("/search/post", search_handlers.SearchPostHandler)
	return r
}

func seedRealisticUsers(tb testing.TB, ctx context.Context, count int) {
	tb.Helper()
	for i := 1; i <= count; i++ {
		fn := firstNames[i%len(firstNames)]
		ln := lastNames[(i/len(firstNames))%len(lastNames)]
		username := fmt.Sprintf("%s_%s_%05d", fn, ln, i)
		if err := cache_service.UpdateUserLiteInSpeedCache(ctx, lite_models.UserLiteRequest{
			ID:         int64(i),
			Username:   username,
			Grade:      variables.UserGradeUser,
			TrustScore: float64(50+(i%50)) / 100.0,
		}); err != nil {
			tb.Fatalf("seed user %d failed: %v", i, err)
		}
		if i%3 == 0 {
			if err := cache_service.MarkUserOnline(ctx, int64(i)); err != nil {
				tb.Fatalf("mark user %d online failed: %v", i, err)
			}
		}
	}
}

func seedRealisticCommunities(tb testing.TB, ctx context.Context, count int) {
	tb.Helper()
	for i := 1; i <= count; i++ {
		pfx := commPrefixes[i%len(commPrefixes)]
		if err := cache_service.StoreCommunityLiteInSpeedCache(ctx, lite_models.CommunityLiteRequest{
			ID:          int64(i),
			Name:        fmt.Sprintf("%s_club_%04d", pfx, i),
			Description: "Realistic benchmark community",
			MemberCount: 10 + (i % 5000),
		}); err != nil {
			tb.Fatalf("seed community %d failed: %v", i, err)
		}
	}
}

func seedRealisticTags(tb testing.TB, ctx context.Context, count int) {
	tb.Helper()
	for i := 1; i <= count; i++ {
		topic := tagTopics[i%len(tagTopics)]
		tag := fmt.Sprintf("%s_%05d", topic, i)
		if err := cache_service.StoreTagInSpeedCache(ctx, tag); err != nil {
			tb.Fatalf("seed tag %d failed: %v", i, err)
		}
	}
}

func seedRealisticPostsAndSettings(tb testing.TB, ctx context.Context, count int) {
	tb.Helper()
	lang := variables.DefaultContentLanguage
	if err := object_cache_service.SetUserSettings(ctx, user_settings_models.UserSettingsPayload{
		ID:     42,
		UserID: 42,
		DisplayAndContent: user_settings_models.DisplayAndContentSettings{
			Language: lang,
		},
	}); err != nil {
		tb.Fatalf("seed caller settings failed: %v", err)
	}

	const batchSize = 500
	batch := make([]post_models.PostPayload, 0, batchSize)
	subKeyLikes := variables.StrictRankSubKey(variables.StrictTypeLikes, lang)

	for i := 1; i <= count; i++ {
		likes := (i * 17) % 50_000
		p := post_models.PostPayload{
			ID:         int64(i),
			UserID:     int64(1 + (i % benchUsersCount)),
			Content:    fmt.Sprintf("Benchmark post %d #go #tech", i),
			Visibility: variables.PostVisibilityAll,
			LikeCount:  likes,
			ViewCount:  likes * 10,
			Lang:       lang,
		}
		batch = append(batch, p)
		if err := redis.RankedPosts.ZAdd(ctx, subKeyLikes, float64(likes), int64(i)); err != nil {
			tb.Fatalf("seed ranked post %d failed: %v", i, err)
		}
		if len(batch) == batchSize {
			if err := object_cache_service.SetPostsInObjectCacheBatch(ctx, batch); err != nil {
				tb.Fatalf("seed posts batch failed: %v", err)
			}
			batch = batch[:0]
		}
	}
	if len(batch) > 0 {
		if err := object_cache_service.SetPostsInObjectCacheBatch(ctx, batch); err != nil {
			tb.Fatalf("seed final posts batch failed: %v", err)
		}
	}
}

func BenchmarkRealisticAutocompleteTag_10kTags(b *testing.B) {
	env := test.SetupRealBenchEnvTB(b)
	ctx := context.Background()
	require.NoError(b, env.FlushRedis(ctx))
	seedRealisticTags(b, ctx, benchTagsCount)

	r := newSearchBenchRouter("bench-realistic-tags")
	body := []byte(`{"query":"go","offset":0,"limit":15}`)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		req := httptest.NewRequest(http.MethodPost, "/search/autocomplete/tags", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
		}
	}
}

func BenchmarkRealisticAutocompleteText_10kUsers_1kComms(b *testing.B) {
	env := test.SetupRealBenchEnvTB(b)
	ctx := context.Background()
	require.NoError(b, env.FlushRedis(ctx))
	seedRealisticUsers(b, ctx, benchUsersCount)
	seedRealisticCommunities(b, ctx, benchCommunitiesCount)

	r := newSearchBenchRouter("bench-realistic-text")
	body := []byte(`{"query":"alice","offset":0,"limit":10}`)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		req := httptest.NewRequest(http.MethodPost, "/search/autocomplete/text", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
		}
	}
}

func BenchmarkRealisticSearchPost_10kPosts_10kUsers(b *testing.B) {
	env := test.SetupRealBenchEnvTB(b)
	ctx := context.Background()
	require.NoError(b, env.ResetAll(ctx))

	seedRealisticUsers(b, ctx, benchUsersCount)
	seedRealisticPostsAndSettings(b, ctx, benchPostsCount)

	r := newSearchBenchRouter("bench-realistic-post")
	body := []byte(fmt.Sprintf(`{"query":"","filter":"likes","lang":%d,"offset":0,"limit":10}`, variables.DefaultContentLanguage))

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		req := httptest.NewRequest(http.MethodPost, "/search/post", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
		}
	}
}
