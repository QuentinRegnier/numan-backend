package admin_handlers_benchmark_test

import (
	"net/http"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/admin_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/gin-gonic/gin"
)

func BenchmarkGetDelegationSwitchHandler(b *testing.B) {
	gin.SetMode(gin.TestMode)
	_ = test.SetupTestRedisTB(b)

	r := gin.New()
	r.GET("/admin/moderation/delegation-switch", admin_handlers.GetDelegationSwitchHandler)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		doBenchJSONRequest(b, r, http.MethodGet, "/admin/moderation/delegation-switch", nil)
	}
}
