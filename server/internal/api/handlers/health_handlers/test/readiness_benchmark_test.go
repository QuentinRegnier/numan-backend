package health_handlers_benchmark_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/health_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/health_service"
	"github.com/gin-gonic/gin"
)

func BenchmarkReadinessHandler(b *testing.B) {
	gin.SetMode(gin.TestMode)
	health_service.SetNodeIdentity("dc-eu-1", "api_node", 1)
	b.Cleanup(func() {
		health_service.SetNodeIdentity("", "", 0)
		health_service.SetShuttingDown(false)
	})

	okFn := func(context.Context) error { return nil }
	r := gin.New()
	r.GET("/readyz", health_handlers.NewReadinessHandler(health_service.ReadinessChecker{
		CheckRedis:        okFn,
		CheckRedisObjects: okFn,
		CheckPostgres:     okFn,
		CheckMongo:        okFn,
	}))

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/readyz", nil))
		if w.Code != http.StatusOK {
			b.Fatalf("expected 200, got %d", w.Code)
		}
	}
}
