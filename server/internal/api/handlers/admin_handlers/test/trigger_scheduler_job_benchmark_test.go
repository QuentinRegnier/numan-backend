package admin_handlers_benchmark_test

import (
	"context"
	"net/http"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/admin_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/scheduler_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/scheduler_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func BenchmarkTriggerSchedulerJobHandler(b *testing.B) {
	gin.SetMode(gin.TestMode)
	env := test.SetupRealBenchEnvTB(b)
	require.NoError(b, env.FlushRedis(context.Background()))

	eng := scheduler_service.NewEngine("dc-eu-1", scheduler_service.DefaultRegimeConfig(), nil)
	eng.Register(scheduler_service.JobDefinition{
		Name:      "bench_manual_job",
		Category:  "hygiene",
		MinRegime: scheduler_models.RegimeDeepIdle,
		LockScope: scheduler_models.LockScopeLocalDC,
		Fn: func(_ context.Context, cp scheduler_models.JobCheckpoint, _ bool) (scheduler_models.JobCheckpoint, bool, error) {
			return cp, true, nil
		},
	})
	scheduler_service.SetDefault(eng)
	b.Cleanup(func() { scheduler_service.SetDefault(nil) })

	r := gin.New()
	r.POST("/admin/scheduler/jobs/trigger", func(c *gin.Context) {
		c.Set("userID", int64(1))
		c.Set("user_grade", variables.UserGradeAdmin)
		admin_handlers.TriggerSchedulerJobHandler(c)
	})

	payload := []byte(`{"job_name":"bench_manual_job","force":true}`)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		doBenchJSONRequest(b, r, http.MethodPost, "/admin/scheduler/jobs/trigger", payload)
	}
}
