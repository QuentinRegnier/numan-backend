package two_factor_handlers_benchmark_test

import (
	"crypto/ed25519"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/two_factor_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/gin-gonic/gin"
)

func BenchmarkGetPasskeysHandler(b *testing.B) {
	gin.SetMode(gin.TestMode)
	test.SetupTestRedisTB(b)
	pub, _, err := ed25519.GenerateKey(nil)
	if err != nil {
		b.Fatalf("generate ed25519 key: %v", err)
	}
	seedBenchPasskey(b, 5002, 42, "cred-bench-get", pub, 1)

	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("trace_id", "bench-2fa-get-pk")
		c.Set("userID", int64(42))
		c.Next()
	})
	r.GET("/auth/passkeys", two_factor_handlers.GetPasskeysHandler)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		req := httptest.NewRequest(http.MethodGet, "/auth/passkeys", nil)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
		}
	}
}
