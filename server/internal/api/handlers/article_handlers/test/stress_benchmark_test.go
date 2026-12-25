package article_handlers_benchmark_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/article_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/article_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/media_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/gin-gonic/gin"
	"github.com/lib/pq"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/bson"
)

const stressArticlePageLimit = 20

func stressArticleBenchmarks() []test.StressBenchEntry {
	poolVol := "100 articles"
	pageVol := fmt.Sprintf("%d/100 articles", stressArticlePageLimit)
	return []test.StressBenchEntry{
		{Name: "BenchmarkStressGetArticle_Redis", Route: "POST /articles/get", Mode: test.StressModeRedis, Volume: poolVol, Fn: BenchmarkStressGetArticle_Redis},
		{Name: "BenchmarkStressGetArticle_Mongo", Route: "POST /articles/get", Mode: test.StressModeMongo, Volume: poolVol, Fn: BenchmarkStressGetArticle_Mongo},
		{Name: "BenchmarkStressGetArticle_Postgres", Route: "POST /articles/get", Mode: test.StressModePostgres, Volume: poolVol, Fn: BenchmarkStressGetArticle_Postgres},

		{Name: "BenchmarkStressListArticles_Redis", Route: "POST /articles/list", Mode: test.StressModeRedis, Volume: pageVol, Fn: BenchmarkStressListArticles_Redis},
		{Name: "BenchmarkStressListArticles_Mongo", Route: "POST /articles/list", Mode: test.StressModeMongo, Volume: pageVol, Fn: BenchmarkStressListArticles_Mongo},
		{Name: "BenchmarkStressListArticles_Postgres", Route: "POST /articles/list", Mode: test.StressModePostgres, Volume: pageVol, Fn: BenchmarkStressListArticles_Postgres},
	}
}

func makeArticleStressRouter(uid int64) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	auth := func(c *gin.Context) {
		c.Set("userID", uid)
		c.Set("user_grade", variables.UserGradeUser)
		c.Next()
	}
	r.POST("/articles/get", auth, article_handlers.GetArticleHandler)
	r.POST("/articles/list", auth, article_handlers.ListArticlesHandler)
	return r
}

func normalizeStressArticles(ds *test.StressDataset) []article_models.ArticlePayload {
	articles := make([]article_models.ArticlePayload, len(ds.Articles))
	for i, a := range ds.Articles {
		a.Visibility = variables.ArticleVisibilityPublished
		a.CreatedAt = ds.NowMs - int64(i*1000)
		a.UpdatedAt = a.CreatedAt
		articles[i] = a
	}
	return articles
}

func seedArticlesAndMedia(b *testing.B, ctx context.Context, env *test.RealBenchEnv, ds *test.StressDataset, articles []article_models.ArticlePayload) {
	b.Helper()
	mediaDocs := make([]any, 0, len(articles)*2)
	articleDocs := make([]any, 0, len(articles))

	tx, err := env.Postgres.BeginTx(ctx, nil)
	require.NoError(b, err)
	defer func() { _ = tx.Rollback() }()

	_, err = tx.ExecContext(ctx, `TRUNCATE TABLE content.articles CASCADE`)
	require.NoError(b, err)

	stmtMedia, err := tx.PrepareContext(ctx, pq.CopyInSchema("content", "media",
		"id", "owner_id", "storage_path", "visibility", "created_at", "updated_at",
	))
	require.NoError(b, err)

	seenMedia := make(map[int64]struct{}, len(articles)*2)
	for _, a := range articles {
		if a.CoverMediaID > 0 {
			if _, ok := seenMedia[a.CoverMediaID]; !ok {
				seenMedia[a.CoverMediaID] = struct{}{}
				p := fmt.Sprintf("articles/cover_%d.avif", a.ID)
				_, err = stmtMedia.ExecContext(ctx, a.CoverMediaID, ds.PrimaryUserID, p, variables.MediaVisibilityPublic, ds.NowMs, ds.NowMs)
				require.NoError(b, err)
				mediaDocs = append(mediaDocs, bson.D{
					{Key: "id", Value: a.CoverMediaID},
					{Key: "owner_id", Value: ds.PrimaryUserID},
					{Key: "storage_path", Value: p},
					{Key: "visibility", Value: int32(variables.MediaVisibilityPublic)},
					{Key: "created_at", Value: ds.NowMs},
					{Key: "updated_at", Value: ds.NowMs},
				})
			}
		}
		if a.MarkdownMediaID > 0 {
			if _, ok := seenMedia[a.MarkdownMediaID]; !ok {
				seenMedia[a.MarkdownMediaID] = struct{}{}
				p := fmt.Sprintf("articles/doc_%d.md", a.ID)
				_, err = stmtMedia.ExecContext(ctx, a.MarkdownMediaID, ds.PrimaryUserID, p, variables.MediaVisibilityPublic, ds.NowMs, ds.NowMs)
				require.NoError(b, err)
				mediaDocs = append(mediaDocs, bson.D{
					{Key: "id", Value: a.MarkdownMediaID},
					{Key: "owner_id", Value: ds.PrimaryUserID},
					{Key: "storage_path", Value: p},
					{Key: "visibility", Value: int32(variables.MediaVisibilityPublic)},
					{Key: "created_at", Value: ds.NowMs},
					{Key: "updated_at", Value: ds.NowMs},
				})
			}
		}
	}
	_, err = stmtMedia.ExecContext(ctx)
	require.NoError(b, err)
	require.NoError(b, stmtMedia.Close())

	stmtArticles, err := tx.PrepareContext(ctx, pq.CopyInSchema("content", "articles",
		"id", "title", "summary", "cover_media_id", "markdown_media_id", "attachment_media_ids",
		"partner_url", "visibility", "expires_at", "created_at", "updated_at",
	))
	require.NoError(b, err)
	for _, a := range articles {
		var coverID, mdID any
		if a.CoverMediaID > 0 {
			coverID = a.CoverMediaID
		}
		if a.MarkdownMediaID > 0 {
			mdID = a.MarkdownMediaID
		}
		_, err = stmtArticles.ExecContext(ctx,
			a.ID, a.Title, a.Summary, coverID, mdID, pq.Array([]int64{}),
			nil, a.Visibility, nil, a.CreatedAt, a.UpdatedAt,
		)
		require.NoError(b, err)
		articleDocs = append(articleDocs, bson.D{
			{Key: "id", Value: a.ID},
			{Key: "title", Value: a.Title},
			{Key: "summary", Value: a.Summary},
			{Key: "cover_media_id", Value: a.CoverMediaID},
			{Key: "markdown_media_id", Value: a.MarkdownMediaID},
			{Key: "attachment_media_ids", Value: bson.A{}},
			{Key: "partner_url", Value: ""},
			{Key: "visibility", Value: int32(a.Visibility)},
			{Key: "expires_at", Value: int64(0)},
			{Key: "created_at", Value: a.CreatedAt},
			{Key: "updated_at", Value: a.UpdatedAt},
		})
	}
	_, err = stmtArticles.ExecContext(ctx)
	require.NoError(b, err)
	require.NoError(b, stmtArticles.Close())
	require.NoError(b, tx.Commit())

	if len(mediaDocs) > 0 {
		_, err = env.MongoDB.Collection("content.media").InsertMany(ctx, mediaDocs)
		require.NoError(b, err)
	}
	if len(articleDocs) > 0 {
		_, err = env.MongoDB.Collection(variables.MongoCollArticles).InsertMany(ctx, articleDocs)
		require.NoError(b, err)
	}
}

func seedArticlesL1(b *testing.B, ctx context.Context, ds *test.StressDataset, articles []article_models.ArticlePayload) {
	b.Helper()
	for _, a := range articles {
		if a.CoverMediaID > 0 {
			require.NoError(b, object_cache_service.SetMediaInObjectCache(ctx, media_models.MediaPayload{
				ID: a.CoverMediaID, OwnerID: ds.PrimaryUserID, StoragePath: fmt.Sprintf("articles/cover_%d.avif", a.ID),
				Visibility: variables.MediaVisibilityPublic, CreatedAt: ds.NowMs, UpdatedAt: ds.NowMs,
			}))
		}
		if a.MarkdownMediaID > 0 {
			require.NoError(b, object_cache_service.SetMediaInObjectCache(ctx, media_models.MediaPayload{
				ID: a.MarkdownMediaID, OwnerID: ds.PrimaryUserID, StoragePath: fmt.Sprintf("articles/doc_%d.md", a.ID),
				Visibility: variables.MediaVisibilityPublic, CreatedAt: ds.NowMs, UpdatedAt: ds.NowMs,
			}))
		}
		require.NoError(b, object_cache_service.SetArticleInCache(ctx, a))
	}
}

func runStressGetArticle(b *testing.B, mode string) {
	b.Setenv("PUBLIC_MEDIA_BASE_URL", "https://cdn.numan.app/public")
	env := test.SetupRealBenchEnvTB(b)
	ctx := context.Background()
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	env.SeedRealDataset(b, ctx, ds)
	articles := normalizeStressArticles(ds)
	target := articles[0]
	seedArticlesAndMedia(b, ctx, env, ds, articles)

	switch mode {
	case test.StressModeRedis:
		seedArticlesL1(b, ctx, ds, articles)
	case test.StressModePostgres:
		require.NoError(b, env.CleanMongo(ctx))
	}

	r := makeArticleStressRouter(ds.PrimaryUserID)
	payload, err := json.Marshal(article_models.GetArticleInput{ArticleID: target.ID})
	require.NoError(b, err)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		test.ResetL1ForFallback(b, mode, nil)

		req := httptest.NewRequest(http.MethodPost, "/articles/get", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("[%s] expected 200, got %d: %s", mode, w.Code, w.Body.String())
		}
	}
}

func runStressListArticles(b *testing.B, mode string) {
	b.Setenv("PUBLIC_MEDIA_BASE_URL", "https://cdn.numan.app/public")
	env := test.SetupRealBenchEnvTB(b)
	ctx := context.Background()
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	env.SeedRealDataset(b, ctx, ds)
	articles := normalizeStressArticles(ds)
	seedArticlesAndMedia(b, ctx, env, ds, articles)

	switch mode {
	case test.StressModeRedis:
		seedArticlesL1(b, ctx, ds, articles)
	case test.StressModePostgres:
		require.NoError(b, env.CleanMongo(ctx))
	}

	r := makeArticleStressRouter(ds.PrimaryUserID)
	payload, err := json.Marshal(article_models.GetArticlesInput{Limit: stressArticlePageLimit, Offset: 0})
	require.NoError(b, err)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		test.ResetL1ForFallback(b, mode, nil)

		req := httptest.NewRequest(http.MethodPost, "/articles/list", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("[%s] expected 200, got %d: %s", mode, w.Code, w.Body.String())
		}
	}
}

func BenchmarkStressGetArticle_Redis(b *testing.B) { runStressGetArticle(b, test.StressModeRedis) }
func BenchmarkStressGetArticle_Mongo(b *testing.B) { runStressGetArticle(b, test.StressModeMongo) }
func BenchmarkStressGetArticle_Postgres(b *testing.B) {
	runStressGetArticle(b, test.StressModePostgres)
}

func BenchmarkStressListArticles_Redis(b *testing.B) {
	runStressListArticles(b, test.StressModeRedis)
}
func BenchmarkStressListArticles_Mongo(b *testing.B) {
	runStressListArticles(b, test.StressModeMongo)
}
func BenchmarkStressListArticles_Postgres(b *testing.B) {
	runStressListArticles(b, test.StressModePostgres)
}
