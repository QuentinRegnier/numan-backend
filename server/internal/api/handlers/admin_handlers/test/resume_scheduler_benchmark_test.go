package admin_handlers_benchmark_test

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/admin_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/scheduler_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func BenchmarkResumeSchedulerHandler(b *testing.B) {
	gin.SetMode(gin.TestMode)
	env := test.SetupRealBenchEnvTB(b)
	require.NoError(b, env.FlushRedis(context.Background()))
	scheduler_service.SetDefault(nil)
	require.NoError(b, scheduler_service.PauseGlobal(context.Background(), 10*time.Minute, "maintenance"))

	r := gin.New()
	r.POST("/admin/scheduler/resume", func(c *gin.Context) {
		c.Set("userID", int64(1))
		c.Set("user_grade", variables.UserGradeAdmin)
		admin_handlers.ResumeSchedulerHandler(c)
	})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		doBenchJSONRequest(b, r, http.MethodPost, "/admin/scheduler/resume", nil)
	}
}
