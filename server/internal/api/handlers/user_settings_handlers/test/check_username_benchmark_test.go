package user_settings_handlers_benchmark_test

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/user_settings_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/cuckoo"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/gin-gonic/gin"
)

func BenchmarkCheckUsernameHandler(b *testing.B) {
	gin.SetMode(gin.TestMode)
	env := test.SetupRealBenchEnvTB(b)
	ctx := context.Background()
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	env.SeedRealDataset(b, ctx, ds)

	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("trace_id", "bench-check-username")
		c.Next()
	})
	r.POST("/check-username", user_settings_handlers.CheckUsernameHandler)

	body := []byte(`{"username":"benchuniqueuser1"}`)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		req := httptest.NewRequest(http.MethodPost, "/check-username", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
		}
	}
}

func BenchmarkCheckUsernameHandler_CuckooWarm(b *testing.B) {
	gin.SetMode(gin.TestMode)
	cuckoo.RegisterFilter(redis.EntityUser, "username", 1024)
	b.Cleanup(func() {
		cuckoo.UnregisterFilter(redis.EntityUser, "username")
	})

	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("trace_id", "bench-check-username-cuckoo-warm")
		c.Next()
	})
	r.POST("/check-username", user_settings_handlers.CheckUsernameHandler)

	body := []byte(`{"username":"benchuniqueuser1"}`)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		req := httptest.NewRequest(http.MethodPost, "/check-username", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
		}
	}
}
