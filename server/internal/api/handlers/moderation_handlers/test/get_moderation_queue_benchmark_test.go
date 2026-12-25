package moderation_handlers_benchmark_test

import (
	"net/http"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/moderation_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/gin-gonic/gin"
)

func BenchmarkGetModerationQueueHandler(b *testing.B) {
	gin.SetMode(gin.TestMode)
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	setupModStressInfra(b, test.StressModeRedis, ds)

	r := gin.New()
	r.POST("/moderation/queue", func(c *gin.Context) {
		c.Set("userID", int64(3001))
		c.Set("user_grade", variables.UserGradeAdmin)
		moderation_handlers.GetModerationQueueHandler(c)
	})
	payload := []byte(`{"limit":20,"offset":0}`)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		doModBenchReq(b, r, http.MethodPost, "/moderation/queue", payload)
	}
}
