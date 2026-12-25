package conversation_handlers_benchmark_test

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/conversation_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/conversation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/gin-gonic/gin"
)

func BenchmarkGetConversationsHandler(b *testing.B) {
	gin.SetMode(gin.TestMode)
	env := test.SetupRealBenchEnvTB(b)
	_ = env.FlushRedis(b.Context())
	seedConvBench(b, 6301, 301, 302)

	r := gin.New()
	r.POST("/conversation/get", func(c *gin.Context) {
		c.Set("userID", int64(301))
		conversation_handlers.GetConversationsHandler(c)
	})
	payload, _ := json.Marshal(conversation_models.GetConversationsInput{ConversationIDs: []int64{6301}})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		doConvBenchReq(b, r, http.MethodPost, "/conversation/get", payload)
	}
}
