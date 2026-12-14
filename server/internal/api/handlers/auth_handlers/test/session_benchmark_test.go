package auth_handlers_benchmark_test

import (
	"database/sql/driver"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/auth_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/gin-gonic/gin"
)

func BenchmarkGetSessionsHandler(b *testing.B) {
	gin.SetMode(gin.TestMode)
	now := domain.NowMillis()
	exp := now + int64(24*time.Hour/time.Millisecond)
	_, cleanup := test.SetupMockDB(&testing.T{}, func(query string, args []driver.NamedValue) (driver.Rows, error) {
		return test.NewMockRows(
			[]string{"id", "device_info", "ip_history", "created_at", "expires_at"},
			[][]driver.Value{{int64(5501), []byte(`{"os":"iOS"}`), `{127.0.0.1}`, now, exp}},
		), nil
	}, nil)
	b.Cleanup(cleanup)

	r := gin.New()
	r.GET("/session/get", func(c *gin.Context) {
		c.Set("userID", int64(1001))
		auth_handlers.GetSessionsHandler(c)
	})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		req := httptest.NewRequest(http.MethodGet, "/session/get", nil)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
		}
	}
}
