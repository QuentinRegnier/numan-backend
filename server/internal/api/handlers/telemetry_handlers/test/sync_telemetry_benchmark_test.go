package telemetry_handlers_benchmark_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/telemetry_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/gin-gonic/gin"
)

func BenchmarkSyncTelemetryHandler(b *testing.B) {
	gin.SetMode(gin.TestMode)
	_ = pkg.InitSnowflake(1)
	test.SetupTestRedisTB(b)

	vec := make([]float64, 224)
	vec[0] = 0.5
	payload := map[string]any{
		"schema_version": 1,
		"vector": map[string]any{
			"dims":   224,
			"values": vec,
		},
		"meta": map[string]any{
			"confidence_score":  0.75,
			"client_updated_at": domain.NowMillis(),
		},
	}
	body, err := json.Marshal(payload)
	if err != nil {
		b.Fatalf("marshal payload failed: %v", err)
	}

	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("trace_id", "bench-sync-telemetry")
		c.Set("userID", int64(42))
		c.Next()
	})
	r.PATCH("/sync/telemetry", telemetry_handlers.SyncTelemetryHandler)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		req := httptest.NewRequest(http.MethodPatch, "/sync/telemetry", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK && w.Code != http.StatusAccepted {
			b.Fatalf("expected 200/202, got %d: %s", w.Code, w.Body.String())
		}
	}
}
