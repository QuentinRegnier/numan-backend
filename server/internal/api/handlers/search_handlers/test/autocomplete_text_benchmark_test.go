package search_handlers_benchmark_test

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/search_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func BenchmarkAutocompleteTextHandler(b *testing.B) {
	gin.SetMode(gin.TestMode)
	env := test.SetupRealBenchEnvTB(b)
	ctx := context.Background()
	require.NoError(b, env.FlushRedis(ctx))

	if err := cache_service.UpdateUserLiteInSpeedCache(ctx, lite_models.UserLiteRequest{
		ID: 501, Username: "alice_dev", Grade: variables.UserGradeUser, TrustScore: 0.90,
	}); err != nil {
		b.Fatalf("seed user lite failed: %v", err)
	}

	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("trace_id", "bench-search-text")
		c.Set("userID", int64(42))
		c.Next()
	})
	r.POST("/search/autocomplete/text", search_handlers.AutocompleteTextHandler)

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
