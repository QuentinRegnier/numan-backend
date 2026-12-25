package search_handlers_benchmark_test

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/search_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/user_settings_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func stressSearchBenchmarks() []test.StressBenchEntry {
	return []test.StressBenchEntry{
		{Name: "BenchmarkStressAutocompleteTag_Redis", Route: "POST /search/autocomplete/tags", Mode: test.StressModeRedis, Volume: "200 tags", Fn: BenchmarkStressAutocompleteTag_Redis},
		{Name: "BenchmarkStressAutocompleteTag_Mongo", Route: "POST /search/autocomplete/tags", Mode: test.StressModeMongo, Volume: "200 tags", Fn: BenchmarkStressAutocompleteTag_Mongo},
		{Name: "BenchmarkStressAutocompleteTag_Postgres", Route: "POST /search/autocomplete/tags", Mode: test.StressModePostgres, Volume: "200 tags", Fn: BenchmarkStressAutocompleteTag_Postgres},

		{Name: "BenchmarkStressAutocompleteText_Redis", Route: "POST /search/autocomplete/text", Mode: test.StressModeRedis, Volume: "500 users", Fn: BenchmarkStressAutocompleteText_Redis},
		{Name: "BenchmarkStressAutocompleteText_Mongo", Route: "POST /search/autocomplete/text", Mode: test.StressModeMongo, Volume: "500 users", Fn: BenchmarkStressAutocompleteText_Mongo},
		{Name: "BenchmarkStressAutocompleteText_Postgres", Route: "POST /search/autocomplete/text", Mode: test.StressModePostgres, Volume: "500 users", Fn: BenchmarkStressAutocompleteText_Postgres},

		{Name: "BenchmarkStressSearchPost_Redis", Route: "POST /search/post", Mode: test.StressModeRedis, Volume: "500p/500u", Fn: BenchmarkStressSearchPost_Redis},
		{Name: "BenchmarkStressSearchPost_Mongo", Route: "POST /search/post", Mode: test.StressModeMongo, Volume: "500p/500u", Fn: BenchmarkStressSearchPost_Mongo},
		{Name: "BenchmarkStressSearchPost_Postgres", Route: "POST /search/post", Mode: test.StressModePostgres, Volume: "500p/500u", Fn: BenchmarkStressSearchPost_Postgres},
	}
}

func BenchmarkStressAutocompleteTag_Redis(b *testing.B) {
	runAutocompleteTagStress(b, test.StressModeRedis)
}
func BenchmarkStressAutocompleteTag_Mongo(b *testing.B) {
	runAutocompleteTagStress(b, test.StressModeMongo)
}
func BenchmarkStressAutocompleteTag_Postgres(b *testing.B) {
	runAutocompleteTagStress(b, test.StressModePostgres)
}
func BenchmarkStressAutocompleteText_Redis(b *testing.B) {
	runAutocompleteTextStress(b, test.StressModeRedis)
}
func BenchmarkStressAutocompleteText_Mongo(b *testing.B) {
	runAutocompleteTextStress(b, test.StressModeMongo)
}
func BenchmarkStressAutocompleteText_Postgres(b *testing.B) {
	runAutocompleteTextStress(b, test.StressModePostgres)
}
func BenchmarkStressSearchPost_Redis(b *testing.B) { runSearchPostStress(b, test.StressModeRedis) }
func BenchmarkStressSearchPost_Mongo(b *testing.B) { runSearchPostStress(b, test.StressModeMongo) }
func BenchmarkStressSearchPost_Postgres(b *testing.B) {
	runSearchPostStress(b, test.StressModePostgres)
}

func runAutocompleteTagStress(b *testing.B, mode string) {
	b.Helper()
	gin.SetMode(gin.TestMode)
	env := test.SetupRealBenchEnvTB(b)
	ctx := context.Background()
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	env.SeedRealDataset(b, ctx, ds)

	switch mode {
	case test.StressModeRedis:
		for _, p := range ds.Posts {
			for _, tag := range p.Hashtags {
				require.NoError(b, cache_service.StoreTagInSpeedCache(ctx, tag))
			}
		}
		for i := 0; i < 200; i++ {
			require.NoError(b, cache_service.StoreTagInSpeedCache(ctx, fmt.Sprintf("golang_%03d", i)))
		}
	case test.StressModePostgres:
		require.NoError(b, env.CleanMongo(ctx))
	}

	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("trace_id", "bench-stress-tags-"+mode)
		c.Set("userID", ds.PrimaryUserID)
		c.Next()
	})
	r.POST("/search/autocomplete/tags", search_handlers.AutocompleteTagHandler)

	body := []byte(`{"query":"go","offset":0,"limit":20}`)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		test.ResetL1ForFallback(b, mode, nil)
		req := httptest.NewRequest(http.MethodPost, "/search/autocomplete/tags", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("mode=%s expected 200, got %d: %s", mode, w.Code, w.Body.String())
		}
	}
}

func runAutocompleteTextStress(b *testing.B, mode string) {
	b.Helper()
	gin.SetMode(gin.TestMode)
	env := test.SetupRealBenchEnvTB(b)
	ctx := context.Background()
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	env.SeedRealDataset(b, ctx, ds)

	if mode == test.StressModePostgres {
		require.NoError(b, env.CleanMongo(ctx))
	}

	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("trace_id", "bench-stress-text-"+mode)
		c.Set("userID", ds.PrimaryUserID)
		c.Next()
	})
	r.POST("/search/autocomplete/text", search_handlers.AutocompleteTextHandler)

	body := []byte(`{"query":"user_","offset":0,"limit":20}`)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		test.ResetL1ForFallback(b, mode, nil)
		req := httptest.NewRequest(http.MethodPost, "/search/autocomplete/text", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("mode=%s expected 200, got %d: %s", mode, w.Code, w.Body.String())
		}
	}
}

func runSearchPostStress(b *testing.B, mode string) {
	b.Helper()
	gin.SetMode(gin.TestMode)
	env := test.SetupRealBenchEnvTB(b)
	ctx := context.Background()
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	env.SeedRealDataset(b, ctx, ds)

	lang := variables.DefaultContentLanguage
	subKeyLikes := variables.StrictRankSubKey(variables.StrictTypeLikes, lang)

	seedRankingAndSettings := func() {
		_ = object_cache_service.SetUserSettings(ctx, user_settings_models.UserSettingsPayload{
			ID:     ds.PrimaryUserID,
			UserID: ds.PrimaryUserID,
			DisplayAndContent: user_settings_models.DisplayAndContentSettings{
				Language: lang,
			},
		})
		for i, p := range ds.Posts {
			_ = redis.RankedPosts.ZAdd(ctx, subKeyLikes, float64(len(ds.Posts)-i), p.ID)
		}
	}

	seedRankingAndSettings()
	if mode == test.StressModePostgres {
		require.NoError(b, env.CleanMongo(ctx))
	}

	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("trace_id", "bench-stress-search-post-"+mode)
		c.Set("userID", ds.PrimaryUserID)
		c.Next()
	})
	r.POST("/search/post", search_handlers.SearchPostHandler)
	body := []byte(fmt.Sprintf(`{"query":"","filter":"likes","lang":%d,"offset":0,"limit":20}`, lang))

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		test.ResetL1ForFallback(b, mode, seedRankingAndSettings)
		req := httptest.NewRequest(http.MethodPost, "/search/post", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("mode=%s expected 200, got %d: %s", mode, w.Code, w.Body.String())
		}
	}
}
