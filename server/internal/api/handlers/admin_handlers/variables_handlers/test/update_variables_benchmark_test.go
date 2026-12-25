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

func BenchmarkUpdateVariablesHandler(b *testing.B) {
	gin.SetMode(gin.TestMode)
	env := test.SetupRealBenchEnvTB(b)
	ctx := context.Background()
	require.NoError(b, env.FlushRedis(ctx))
	require.NoError(b, cache_service.UpdateUserLiteInSpeedCache(ctx, lite_models.UserLiteRequest{
		ID:       4001,
		Username: "admin_bench",
		Grade:    variables.UserGradeAdmin,
	}))

	origFeedPageSize := variables.FeedPageSize
	b.Cleanup(func() { variables.FeedPageSize = origFeedPageSize })

	r := gin.New()
	r.PATCH("/admin/variables/update", func(c *gin.Context) {
		c.Set("userID", int64(4001))
		variables_handlers.UpdateVariablesHandler(c)
	})

	payload := []byte(`{"FeedPageSize": 60}`)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		doBenchJSONRequest(b, r, http.MethodPatch, "/admin/variables/update", payload)
	}
}
