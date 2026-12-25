package report_handlers_benchmark_test

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/report_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/post_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func setupReportRouter(callerID int64) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.POST("/report", func(c *gin.Context) {
		c.Set("userID", callerID)
		report_handlers.CreateReportHandler(c)
	})
	return r
}

func seedUserLite(b *testing.B, id int64, username string, trust float64, grade int) {
	b.Helper()
	err := redis.UsersLite.SetObjectInt64(context.Background(), id, lite_models.UserLiteRequest{
		ID:         id,
		Username:   username,
		TrustScore: trust,
		Grade:      grade,
	})
	require.NoError(b, err)
}

func seedPost(b *testing.B, id int64, authorID int64, iaScore float64) {
	b.Helper()
	err := object_cache_service.SetPostInObjectCache(context.Background(), post_models.PostPayload{
		ID:                id,
		UserID:            authorID,
		Content:           "benchmark post content",
		Visibility:        variables.PostVisibilityAll,
		ViewCount:         1500,
		LikeCount:         120,
		CommentCount:      18,
		TelemetryDwellSum: 45000,
		IAScoreMax:        iaScore,
	})
	require.NoError(b, err)
}

func BenchmarkCreateReportHandler(b *testing.B) {
	env := test.SetupRealBenchEnvTB(b)
	ctx := context.Background()
	require.NoError(b, env.ResetAll(ctx))
	require.NoError(b, pkg.InitSnowflake(1))
	r := setupReportRouter(42)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		payload := []byte(fmt.Sprintf(`{"target_type":0,"target_ids":[%d],"category":1,"reason":"spam"}`, 1000+i))
		b.StartTimer()
		req := httptest.NewRequest(http.MethodPost, "/report", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code < 200 || w.Code >= 300 {
			b.Fatalf("expected 2xx, got %d: %s", w.Code, w.Body.String())
		}
	}
}

func BenchmarkCreateReportHandler_RedisL1Hit(b *testing.B) {
	env := test.SetupRealBenchEnvTB(b)
	ctx := context.Background()
	require.NoError(b, env.ResetAll(ctx))
	require.NoError(b, pkg.InitSnowflake(1))
	seedUserLite(b, 42, "reporter", 0.55, 0)
	seedUserLite(b, 99, "author", 0.55, 0)
	seedPost(b, 1000, 99, 0.25)

	r := setupReportRouter(42)
	payload := []byte(`{"target_type":0,"target_ids":[1000],"category":1,"reason":"spam"}`)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		req := httptest.NewRequest(http.MethodPost, "/report", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code < 200 || w.Code >= 300 {
			b.Fatalf("expected 2xx, got %d: %s", w.Code, w.Body.String())
		}
	}
}

func BenchmarkCreateReportHandler_RedisL1Hit_DistinctPosts(b *testing.B) {
	env := test.SetupRealBenchEnvTB(b)
	ctx := context.Background()
	require.NoError(b, env.ResetAll(ctx))
	require.NoError(b, pkg.InitSnowflake(1))
	seedUserLite(b, 42, "reporter", 0.55, 0)
	seedUserLite(b, 99, "author", 0.55, 0)

	const preseedCount = 5000
	for i := 0; i < preseedCount; i++ {
		seedPost(b, int64(2000+i), 99, 0.15)
	}

	r := setupReportRouter(42)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		payload := []byte(fmt.Sprintf(`{"target_type":0,"target_ids":[%d],"category":1,"reason":"spam"}`, 2000+(i%preseedCount)))
		b.StartTimer()
		req := httptest.NewRequest(http.MethodPost, "/report", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code < 200 || w.Code >= 300 {
			b.Fatalf("expected 2xx, got %d: %s", w.Code, w.Body.String())
		}
	}
}

func BenchmarkCreateReportHandler_UserTarget_L1Hit(b *testing.B) {
	env := test.SetupRealBenchEnvTB(b)
	ctx := context.Background()
	require.NoError(b, env.ResetAll(ctx))
	require.NoError(b, pkg.InitSnowflake(1))
	seedUserLite(b, 42, "reporter", 0.60, 0)
	seedUserLite(b, 777, "vip_target", 0.85, 2)

	r := setupReportRouter(42)
	payload := []byte(`{"target_type":5,"target_ids":[777],"category":2,"reason":"harassment"}`)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		req := httptest.NewRequest(http.MethodPost, "/report", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code < 200 || w.Code >= 300 {
			b.Fatalf("expected 2xx, got %d: %s", w.Code, w.Body.String())
		}
	}
}

func BenchmarkCreateReportHandler_Batch20Targets_L1Hit(b *testing.B) {
	env := test.SetupRealBenchEnvTB(b)
	ctx := context.Background()
	require.NoError(b, env.ResetAll(ctx))
	require.NoError(b, pkg.InitSnowflake(1))
	seedUserLite(b, 42, "reporter", 0.60, 0)
	seedUserLite(b, 99, "author_a", 0.55, 0)
	seedUserLite(b, 100, "author_b", 0.45, 1)

	var ids []string
	for i := 0; i < 20; i++ {
		postID := int64(5000 + i)
		authorID := int64(99)
		if i%2 == 1 {
			authorID = 100
		}
		seedPost(b, postID, authorID, 0.20)
		ids = append(ids, fmt.Sprintf("%d", postID))
	}
	payload := []byte(fmt.Sprintf(`{"target_type":0,"target_ids":[%s],"category":1,"reason":"spam wave"}`, strings.Join(ids, ",")))

	r := setupReportRouter(42)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		req := httptest.NewRequest(http.MethodPost, "/report", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code < 200 || w.Code >= 300 {
			b.Fatalf("expected 2xx, got %d: %s", w.Code, w.Body.String())
		}
	}
}

func BenchmarkCreateReportHandler_ShadowbanPath_L1Hit(b *testing.B) {
	env := test.SetupRealBenchEnvTB(b)
	ctx := context.Background()
	require.NoError(b, env.ResetAll(ctx))
	require.NoError(b, pkg.InitSnowflake(1))
	seedUserLite(b, 1, "vip_reporter", 0.90, 2)
	seedUserLite(b, 2, "newbie_author", 0.20, 0)
	seedPost(b, 9000, 2, 0.70)

	r := setupReportRouter(1)
	payload := []byte(`{"target_type":0,"target_ids":[9000],"category":8,"reason":"illegal"}`)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		req := httptest.NewRequest(http.MethodPost, "/report", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code < 200 || w.Code >= 300 {
			b.Fatalf("expected 2xx, got %d: %s", w.Code, w.Body.String())
		}
	}
}

func BenchmarkCreateReportHandler_PostgresL3Fallback(b *testing.B) {
	env := test.SetupRealBenchEnvTB(b)
	ctx := context.Background()
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	env.SeedRealDataset(b, ctx, ds)
	require.NoError(b, env.CleanMongo(ctx))
	require.NoError(b, pkg.InitSnowflake(1))

	r := setupReportRouter(ds.PrimaryUserID)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		payload := []byte(fmt.Sprintf(`{"target_type":0,"target_ids":[%d],"category":1,"reason":"spam"}`, 8000+i))
		b.StartTimer()
		req := httptest.NewRequest(http.MethodPost, "/report", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code < 200 || w.Code >= 300 {
			b.Fatalf("expected 2xx, got %d: %s", w.Code, w.Body.String())
		}
	}
}

func BenchmarkCreateReportHandler_InvalidPayload(b *testing.B) {
	env := test.SetupRealBenchEnvTB(b)
	ctx := context.Background()
	require.NoError(b, env.FlushRedis(ctx))
	require.NoError(b, pkg.InitSnowflake(1))
	r := setupReportRouter(42)
	payload := []byte(`{"target_type":99,"target_ids":[],"category":0}`)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		req := httptest.NewRequest(http.MethodPost, "/report", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusBadRequest {
			b.Fatalf("expected 400, got %d: %s", w.Code, w.Body.String())
		}
	}
}
