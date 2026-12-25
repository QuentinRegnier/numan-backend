package admin_handlers_benchmark_test

import (
	"context"
	"net/http"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/admin_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func BenchmarkGetTelemetryOverviewHandler(b *testing.B) {
	gin.SetMode(gin.TestMode)
	env := test.SetupRealBenchEnvTB(b)
	require.NoError(b, env.FlushRedis(context.Background()))

	r := gin.New()
	r.POST("/admin/telemetry/overview", func(c *gin.Context) {
		c.Set("userID", int64(1))
		c.Set("user_grade", variables.UserGradeAdmin)
		admin_handlers.GetTelemetryOverviewHandler(c)
	})

	payload := []byte(`{"datacenter":"dc-eu-1"}`)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		doBenchJSONRequest(b, r, http.MethodPost, "/admin/telemetry/overview", payload)
	}
}
