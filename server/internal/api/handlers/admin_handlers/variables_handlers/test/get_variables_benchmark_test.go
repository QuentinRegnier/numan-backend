package variables_handlers_benchmark_test

import (
	"context"
	"net/http"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/admin_handlers/variables_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func BenchmarkGetVariablesHandler(b *testing.B) {
	gin.SetMode(gin.TestMode)
	env := test.SetupRealBenchEnvTB(b)
	ctx := context.Background()
	require.NoError(b, env.FlushRedis(ctx))
	require.NoError(b, cache_service.UpdateUserLiteInSpeedCache(ctx, lite_models.UserLiteRequest{
		ID:       4001,
		Username: "admin_bench",
		Grade:    variables.UserGradeAdmin,
	}))

	r := gin.New()
	r.GET("/admin/variables/get", func(c *gin.Context) {
		c.Set("userID", int64(4001))
		variables_handlers.GetVariablesHandler(c)
	})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		doBenchJSONRequest(b, r, http.MethodGet, "/admin/variables/get", nil)
	}
}
