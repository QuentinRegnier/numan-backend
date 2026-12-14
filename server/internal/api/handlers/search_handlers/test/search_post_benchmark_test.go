package search_handlers_benchmark_test

import (
	"bytes"
	"database/sql/driver"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/search_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/gin-gonic/gin"
)

func BenchmarkSearchPostHandler(b *testing.B) {
	gin.SetMode(gin.TestMode)
	test.SetupTestRedisTB(b)
	_, dbCleanup := test.SetupMockDB(&testing.T{}, func(query string, args []driver.NamedValue) (driver.Rows, error) {
		return test.NewMockRows([]string{"id"}, nil), nil
	}, nil)
	b.Cleanup(dbCleanup)

	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("trace_id", "bench-search-post")
		c.Set("userID", int64(42))
		c.Next()
	})
	r.POST("/search/post", search_handlers.SearchPostHandler)

	body := []byte(`{"query":"","filter":"likes","offset":0,"limit":10}`)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		req := httptest.NewRequest(http.MethodPost, "/search/post", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
		}
	}
}
