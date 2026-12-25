package article_handlers_benchmark_test

import (
	"bytes"
	"context"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"testing"

	admin_article_handlers "github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/admin_handlers/article_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/article_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/media_models"
	infraMinio "github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/minio"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/bson"
)

const stressArticleMediaCount = 50

func setupAdminArticleStressInfra(b *testing.B, env *test.RealBenchEnv, mode string, ds *test.StressDataset) {
	b.Helper()
	ctx := context.Background()
	now := ds.NowMs
	env.SeedRealDataset(b, ctx, ds)

	_, err := env.Postgres.ExecContext(ctx, `
		INSERT INTO auth.users (id, username, email, password_hash, first_name, last_name, bio, grade, trust_score, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
		ON CONFLICT (id) DO NOTHING
	`, int64(9001), "admin_article", "admin_article@numan.test", "pw-hash-ok", "Admin", "Article", "", int64(variables.UserGradeAdmin), float64(1.0), now, now)
	require.NoError(b, err)

	mediaDocs := make([]any, 0, stressArticleMediaCount*2)
	articleDocs := make([]any, 0, stressArticleMediaCount)
	for i := 0; i < stressArticleMediaCount && i < len(ds.Articles); i++ {
		a := ds.Articles[i]
		_, err = env.Postgres.ExecContext(ctx, `
			INSERT INTO content.media (id, owner_id, storage_path, visibility, created_at, updated_at)
			VALUES ($1, 9001, 'articles/flore.md', $2, $3, $3),
			       ($4, 9001, 'articles/cover.avif', $2, $3, $3)
			ON CONFLICT (id) DO NOTHING
		`, a.MarkdownMediaID, int16(variables.MediaVisibilityPending), now, a.CoverMediaID)
		require.NoError(b, err)

		_, err = env.Postgres.ExecContext(ctx, `
			INSERT INTO content.articles (id, title, summary, cover_media_id, markdown_media_id, visibility, created_at, updated_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $7)
			ON CONFLICT (id) DO NOTHING
		`, a.ID, a.Title, a.Summary, a.CoverMediaID, a.MarkdownMediaID, int16(variables.ArticleVisibilityPublished), now)
		require.NoError(b, err)

		mediaDocs = append(mediaDocs,
			bson.D{
				{Key: "id", Value: a.MarkdownMediaID},
				{Key: "owner_id", Value: int64(9001)},
				{Key: "storage_path", Value: "articles/flore.md"},
				{Key: "visibility", Value: int32(variables.MediaVisibilityPending)},
				{Key: "created_at", Value: now},
				{Key: "updated_at", Value: now},
			},
			bson.D{
				{Key: "id", Value: a.CoverMediaID},
				{Key: "owner_id", Value: int64(9001)},
				{Key: "storage_path", Value: "articles/cover.avif"},
				{Key: "visibility", Value: int32(variables.MediaVisibilityPending)},
				{Key: "created_at", Value: now},
				{Key: "updated_at", Value: now},
			},
		)
		articleDocs = append(articleDocs, bson.D{
			{Key: "id", Value: a.ID},
			{Key: "title", Value: a.Title},
			{Key: "summary", Value: a.Summary},
			{Key: "cover_media_id", Value: a.CoverMediaID},
			{Key: "markdown_media_id", Value: a.MarkdownMediaID},
			{Key: "visibility", Value: int32(variables.ArticleVisibilityPublished)},
			{Key: "created_at", Value: now},
			{Key: "updated_at", Value: now},
		})
	}
	if len(mediaDocs) > 0 {
		_, err = env.MongoDB.Collection("content.media").InsertMany(ctx, mediaDocs)
		require.NoError(b, err)
	}
	if len(articleDocs) > 0 {
		_, err = env.MongoDB.Collection("content.articles").InsertMany(ctx, articleDocs)
		require.NoError(b, err)
	}

	if mode == test.StressModeRedis {
		for i := 0; i < stressArticleMediaCount && i < len(ds.Articles); i++ {
			a := ds.Articles[i]
			require.NoError(b, object_cache_service.SetMediaInObjectCache(ctx, media_models.MediaPayload{
				ID: a.MarkdownMediaID, OwnerID: 9001, StoragePath: "articles/flore.md", Visibility: variables.MediaVisibilityPending, CreatedAt: now, UpdatedAt: now,
			}))
			require.NoError(b, object_cache_service.SetMediaInObjectCache(ctx, media_models.MediaPayload{
				ID: a.CoverMediaID, OwnerID: 9001, StoragePath: "articles/cover.avif", Visibility: variables.MediaVisibilityPending, CreatedAt: now, UpdatedAt: now,
			}))
			require.NoError(b, object_cache_service.SetArticleInCache(ctx, article_models.ArticlePayload{
				ID: a.ID, Title: a.Title, Summary: a.Summary, CoverMediaID: a.CoverMediaID, MarkdownMediaID: a.MarkdownMediaID,
				Visibility: variables.ArticleVisibilityPublished, CreatedAt: now, UpdatedAt: now,
			}))
		}
	}
	if mode == test.StressModePostgres {
		require.NoError(b, env.CleanMongo(ctx))
	}
}

func makeAdminArticleFullRouter() *gin.Engine {
	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("userID", int64(9001))
		c.Set("user_grade", variables.UserGradeAdmin)
		c.Next()
	})
	r.POST("/admin/articles/create", admin_article_handlers.CreateArticleHandler)
	r.POST("/admin/articles/set", admin_article_handlers.CreateArticleHandler)
	r.PUT("/admin/articles/update", admin_article_handlers.UpdateArticleHandler)
	r.DELETE("/admin/articles/delete", admin_article_handlers.DeleteArticleHandler)
	r.POST("/admin/articles/media/upload", admin_article_handlers.UploadArticleAssetHandler)
	r.POST("/admin/articles/upload", admin_article_handlers.UploadArticleAssetHandler)
	return r
}

func runStressCreateArticle(b *testing.B, mode, path string) {
	b.Helper()
	gin.SetMode(gin.TestMode)
	b.Setenv("PUBLIC_MEDIA_BASE_URL", "https://cdn.numan.app/public")
	env := test.SetupRealBenchEnvTB(b)
	require.NoError(b, pkg.InitSnowflake(1))

	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	setupAdminArticleStressInfra(b, env, mode, ds)
	r := makeAdminArticleFullRouter()

	visPub := variables.ArticleVisibilityPublished
	payload, err := json.Marshal(article_models.CreateArticleInput{
		Title:           "Café de Flore — Stress",
		Summary:         "Guide complet du célèbre café parisien pour benchmark.",
		CoverMediaID:    ds.Articles[0].CoverMediaID,
		MarkdownMediaID: ds.Articles[0].MarkdownMediaID,
		Visibility:      &visPub,
	})
	require.NoError(b, err)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		test.ResetL1ForFallback(b, mode, nil)
		doBenchJSONRequest(b, r, http.MethodPost, path, payload)
	}
}

func runStressUpdateArticle(b *testing.B, mode string) {
	b.Helper()
	gin.SetMode(gin.TestMode)
	b.Setenv("PUBLIC_MEDIA_BASE_URL", "https://cdn.numan.app/public")
	env := test.SetupRealBenchEnvTB(b)
	require.NoError(b, pkg.InitSnowflake(1))

	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	setupAdminArticleStressInfra(b, env, mode, ds)
	r := makeAdminArticleFullRouter()

	newTitle := "Titre mis à jour — Stress"
	payload, err := json.Marshal(article_models.UpdateArticleInput{
		ArticleID: ds.Articles[0].ID,
		Title:     &newTitle,
	})
	require.NoError(b, err)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		test.ResetL1ForFallback(b, mode, nil)
		doBenchJSONRequest(b, r, http.MethodPut, "/admin/articles/update", payload)
	}
}

func runStressDeleteArticle(b *testing.B, mode string) {
	b.Helper()
	gin.SetMode(gin.TestMode)
	env := test.SetupRealBenchEnvTB(b)
	require.NoError(b, pkg.InitSnowflake(1))

	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	setupAdminArticleStressInfra(b, env, mode, ds)
	r := makeAdminArticleFullRouter()
	ctx := context.Background()
	a := ds.Articles[0]

	payload, err := json.Marshal(article_models.DeleteArticleInput{ArticleID: a.ID})
	require.NoError(b, err)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if mode == test.StressModeRedis {
			b.StopTimer()
			require.NoError(b, object_cache_service.SetArticleInCache(ctx, article_models.ArticlePayload{
				ID: a.ID, Title: a.Title, Summary: a.Summary, CoverMediaID: a.CoverMediaID, MarkdownMediaID: a.MarkdownMediaID,
				Visibility: variables.ArticleVisibilityPublished, CreatedAt: ds.NowMs, UpdatedAt: ds.NowMs,
			}))
			b.StartTimer()
		} else {
			test.ResetL1ForFallback(b, mode, nil)
		}
		doBenchJSONRequest(b, r, http.MethodDelete, "/admin/articles/delete", payload)
	}
}

func runStressUploadArticleAsset(b *testing.B, mode, path string) {
	b.Helper()
	gin.SetMode(gin.TestMode)
	b.Setenv("PUBLIC_MEDIA_BASE_URL", "https://cdn.numan.app/public")
	b.Setenv("MINIO_PUBLIC_BUCKET_NAME", "numan-public")

	env := test.SetupRealBenchEnvTB(b)
	origMinio := infraMinio.MinioClient
	fakeS3, minioClient := test.SetupTestMinio(&testing.T{})
	infraMinio.MinioClient = minioClient
	b.Cleanup(func() {
		fakeS3.Server.Close()
		infraMinio.MinioClient = origMinio
	})
	require.NoError(b, pkg.InitSnowflake(1))

	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	setupAdminArticleStressInfra(b, env, mode, ds)
	r := makeAdminArticleFullRouter()

	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	fw, err := mw.CreateFormFile("file", "flore.md")
	require.NoError(b, err)
	_, err = fw.Write([]byte("# Café de Flore\n\nContenu benchmark Markdown stress.\n"))
	require.NoError(b, err)
	require.NoError(b, mw.Close())
	rawBody := body.Bytes()
	contentType := mw.FormDataContentType()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		test.ResetL1ForFallback(b, mode, nil)
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(rawBody))
		req.Header.Set("Content-Type", contentType)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code < 200 || w.Code >= 300 {
			b.Fatalf("[%s] expected 2xx, got %d: %s", mode, w.Code, w.Body.String())
		}
	}
}

func BenchmarkStressCreateArticle_Redis(b *testing.B) {
	runStressCreateArticle(b, test.StressModeRedis, "/admin/articles/create")
}
func BenchmarkStressCreateArticle_Mongo(b *testing.B) {
	runStressCreateArticle(b, test.StressModeMongo, "/admin/articles/create")
}
func BenchmarkStressCreateArticle_Postgres(b *testing.B) {
	runStressCreateArticle(b, test.StressModePostgres, "/admin/articles/create")
}

func BenchmarkStressCreateArticleAlias_Redis(b *testing.B) {
	runStressCreateArticle(b, test.StressModeRedis, "/admin/articles/set")
}
func BenchmarkStressCreateArticleAlias_Mongo(b *testing.B) {
	runStressCreateArticle(b, test.StressModeMongo, "/admin/articles/set")
}
func BenchmarkStressCreateArticleAlias_Postgres(b *testing.B) {
	runStressCreateArticle(b, test.StressModePostgres, "/admin/articles/set")
}

func BenchmarkStressUpdateArticle_Redis(b *testing.B) {
	runStressUpdateArticle(b, test.StressModeRedis)
}
func BenchmarkStressUpdateArticle_Mongo(b *testing.B) {
	runStressUpdateArticle(b, test.StressModeMongo)
}
func BenchmarkStressUpdateArticle_Postgres(b *testing.B) {
	runStressUpdateArticle(b, test.StressModePostgres)
}

func BenchmarkStressDeleteArticle_Redis(b *testing.B) {
	runStressDeleteArticle(b, test.StressModeRedis)
}
func BenchmarkStressDeleteArticle_Mongo(b *testing.B) {
	runStressDeleteArticle(b, test.StressModeMongo)
}
func BenchmarkStressDeleteArticle_Postgres(b *testing.B) {
	runStressDeleteArticle(b, test.StressModePostgres)
}

func BenchmarkStressUploadArticleAsset_Redis(b *testing.B) {
	runStressUploadArticleAsset(b, test.StressModeRedis, "/admin/articles/media/upload")
}
func BenchmarkStressUploadArticleAsset_Mongo(b *testing.B) {
	runStressUploadArticleAsset(b, test.StressModeMongo, "/admin/articles/media/upload")
}
func BenchmarkStressUploadArticleAsset_Postgres(b *testing.B) {
	runStressUploadArticleAsset(b, test.StressModePostgres, "/admin/articles/media/upload")
}

func BenchmarkStressUploadArticleAssetAlias_Redis(b *testing.B) {
	runStressUploadArticleAsset(b, test.StressModeRedis, "/admin/articles/upload")
}
func BenchmarkStressUploadArticleAssetAlias_Mongo(b *testing.B) {
	runStressUploadArticleAsset(b, test.StressModeMongo, "/admin/articles/upload")
}
func BenchmarkStressUploadArticleAssetAlias_Postgres(b *testing.B) {
	runStressUploadArticleAsset(b, test.StressModePostgres, "/admin/articles/upload")
}

func stressAdminArticleBenchmarks() []test.StressBenchEntry {
	const vol = "50 articles/100 media"
	return []test.StressBenchEntry{
		{Name: "BenchmarkStressCreateArticle_Redis", Route: "POST /admin/articles/create", Mode: test.StressModeRedis, Volume: vol, Fn: BenchmarkStressCreateArticle_Redis},
		{Name: "BenchmarkStressCreateArticle_Mongo", Route: "POST /admin/articles/create", Mode: test.StressModeMongo, Volume: vol, Fn: BenchmarkStressCreateArticle_Mongo},
		{Name: "BenchmarkStressCreateArticle_Postgres", Route: "POST /admin/articles/create", Mode: test.StressModePostgres, Volume: vol, Fn: BenchmarkStressCreateArticle_Postgres},

		{Name: "BenchmarkStressCreateArticleAlias_Redis", Route: "POST /admin/articles/set", Mode: test.StressModeRedis, Volume: vol, Fn: BenchmarkStressCreateArticleAlias_Redis},
		{Name: "BenchmarkStressCreateArticleAlias_Mongo", Route: "POST /admin/articles/set", Mode: test.StressModeMongo, Volume: vol, Fn: BenchmarkStressCreateArticleAlias_Mongo},
		{Name: "BenchmarkStressCreateArticleAlias_Postgres", Route: "POST /admin/articles/set", Mode: test.StressModePostgres, Volume: vol, Fn: BenchmarkStressCreateArticleAlias_Postgres},

		{Name: "BenchmarkStressUpdateArticle_Redis", Route: "PUT /admin/articles/update", Mode: test.StressModeRedis, Volume: vol, Fn: BenchmarkStressUpdateArticle_Redis},
		{Name: "BenchmarkStressUpdateArticle_Mongo", Route: "PUT /admin/articles/update", Mode: test.StressModeMongo, Volume: vol, Fn: BenchmarkStressUpdateArticle_Mongo},
		{Name: "BenchmarkStressUpdateArticle_Postgres", Route: "PUT /admin/articles/update", Mode: test.StressModePostgres, Volume: vol, Fn: BenchmarkStressUpdateArticle_Postgres},

		{Name: "BenchmarkStressDeleteArticle_Redis", Route: "DELETE /admin/articles/delete", Mode: test.StressModeRedis, Volume: vol, Fn: BenchmarkStressDeleteArticle_Redis},
		{Name: "BenchmarkStressDeleteArticle_Mongo", Route: "DELETE /admin/articles/delete", Mode: test.StressModeMongo, Volume: vol, Fn: BenchmarkStressDeleteArticle_Mongo},
		{Name: "BenchmarkStressDeleteArticle_Postgres", Route: "DELETE /admin/articles/delete", Mode: test.StressModePostgres, Volume: vol, Fn: BenchmarkStressDeleteArticle_Postgres},

		{Name: "BenchmarkStressUploadArticleAsset_Redis", Route: "POST /admin/articles/media/upload", Mode: test.StressModeRedis, Volume: vol, Fn: BenchmarkStressUploadArticleAsset_Redis},
		{Name: "BenchmarkStressUploadArticleAsset_Mongo", Route: "POST /admin/articles/media/upload", Mode: test.StressModeMongo, Volume: vol, Fn: BenchmarkStressUploadArticleAsset_Mongo},
		{Name: "BenchmarkStressUploadArticleAsset_Postgres", Route: "POST /admin/articles/media/upload", Mode: test.StressModePostgres, Volume: vol, Fn: BenchmarkStressUploadArticleAsset_Postgres},

		{Name: "BenchmarkStressUploadArticleAssetAlias_Redis", Route: "POST /admin/articles/upload", Mode: test.StressModeRedis, Volume: vol, Fn: BenchmarkStressUploadArticleAssetAlias_Redis},
		{Name: "BenchmarkStressUploadArticleAssetAlias_Mongo", Route: "POST /admin/articles/upload", Mode: test.StressModeMongo, Volume: vol, Fn: BenchmarkStressUploadArticleAssetAlias_Mongo},
		{Name: "BenchmarkStressUploadArticleAssetAlias_Postgres", Route: "POST /admin/articles/upload", Mode: test.StressModePostgres, Volume: vol, Fn: BenchmarkStressUploadArticleAssetAlias_Postgres},
	}
}
