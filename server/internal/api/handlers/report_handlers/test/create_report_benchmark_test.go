package report_handlers_benchmark_test

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/report_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func BenchmarkCreateReportHandler(b *testing.B) {
	gin.SetMode(gin.TestMode)
	_ = test.SetupTestRedisTB(b)
	require.NoError(b, pkg.InitSnowflake(1))

	r := gin.New()
	r.POST("/report", func(c *gin.Context) {
		c.Set("userID", int64(42))
		report_handlers.CreateReportHandler(c)
	})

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
