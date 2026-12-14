package admin_handlers_benchmark_test

import (
	"net/http"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/admin_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/scheduler_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/gin-gonic/gin"
)

func BenchmarkGetSchedulerJobsHandler(b *testing.B) {
	gin.SetMode(gin.TestMode)
	_ = test.SetupTestRedisTB(b)

	eng := scheduler_service.NewEngine("dc-eu-1", scheduler_service.DefaultRegimeConfig(), nil)
	scheduler_service.RegisterAllDefaultJobs(eng)
	scheduler_service.SetDefault(eng)
	b.Cleanup(func() { scheduler_service.SetDefault(nil) })

	r := gin.New()
	r.POST("/admin/scheduler/jobs", func(c *gin.Context) {
		c.Set("userID", int64(1))
		c.Set("user_grade", variables.UserGradeAdmin)
		admin_handlers.GetSchedulerJobsHandler(c)
	})

	payload := []byte(`{"datacenter":"dc-eu-1"}`)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		doBenchJSONRequest(b, r, http.MethodPost, "/admin/scheduler/jobs", payload)
	}
}
