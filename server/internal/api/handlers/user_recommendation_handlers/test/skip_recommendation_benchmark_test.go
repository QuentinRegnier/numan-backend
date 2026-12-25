package user_recommendation_handlers_benchmark_test

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/user_recommendation_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/gin-gonic/gin"
)

func BenchmarkSkipUserRecommendationHandler(b *testing.B) {
	gin.SetMode(gin.TestMode)
	_ = pkg.InitSnowflake(1)
	env := test.SetupRealBenchEnvTB(b)
	ctx := context.Background()
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	env.SeedRealDataset(b, ctx, ds)

	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("trace_id", "bench-user-reco-skip")
		c.Set("userID", ds.PrimaryUserID)
		c.Next()
	})
	r.POST("/users/recommendations/skips", user_recommendation_handlers.SkipUserRecommendationHandler)

	body := []byte(fmt.Sprintf(`{"skipped_user_id":%d}`, ds.Users[1].Lite.ID))

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		req := httptest.NewRequest(http.MethodPost, "/users/recommendations/skips", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
		}
	}
}
