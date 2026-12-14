package saved_handlers_benchmark_test

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/saved_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/gin-gonic/gin"
)

func BenchmarkSavePostHandler(b *testing.B) {
	gin.SetMode(gin.TestMode)
	_ = pkg.InitSnowflake(1)
	test.SetupTestRedisTB(b)
	seedSavedBenchData(b, 1001, 2001, 3001)

	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("trace_id", "bench-saved-set")
		c.Set("userID", int64(1001))
		c.Next()
	})
	r.POST("/saved/set", saved_handlers.SavePostHandler)

	body := []byte(`{"post_id":3001}`)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		req := httptest.NewRequest(http.MethodPost, "/saved/set", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
		}
	}
}

func BenchmarkUnsavePostHandler(b *testing.B) {
	gin.SetMode(gin.TestMode)
	_ = pkg.InitSnowflake(1)
	test.SetupTestRedisTB(b)
	seedSavedBenchData(b, 1001, 2001, 3001)

	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("trace_id", "bench-saved-delete")
		c.Set("userID", int64(1001))
		c.Next()
	})
	r.DELETE("/saved/delete", saved_handlers.UnsavePostHandler)

	body := []byte(`{"post_id":3001}`)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		_ = object_cache_service.AddSavedToZSET(context.Background(), 1001, 3001, 1000)
		b.StartTimer()

		req := httptest.NewRequest(http.MethodDelete, "/saved/delete", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
		}
	}
}
