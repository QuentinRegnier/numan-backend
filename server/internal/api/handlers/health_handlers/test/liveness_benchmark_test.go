package health_handlers_benchmark_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/health_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/health_service"
	"github.com/gin-gonic/gin"
)

func BenchmarkLivenessHandler(b *testing.B) {
	gin.SetMode(gin.TestMode)
	health_service.SetNodeIdentity("dc-eu-1", "api_node", 1)
	b.Cleanup(func() { health_service.SetNodeIdentity("", "", 0) })

	r := gin.New()
	r.GET("/healthz", health_handlers.LivenessHandler)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/healthz", nil))
		if w.Code != http.StatusOK {
			b.Fatalf("expected 200, got %d", w.Code)
		}
	}
}
