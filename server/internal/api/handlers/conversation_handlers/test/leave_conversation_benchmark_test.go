package conversation_handlers_benchmark_test

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/conversation_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/conversation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func BenchmarkLeaveConversationHandler(b *testing.B) {
	gin.SetMode(gin.TestMode)
	env := test.SetupRealBenchEnvTB(b)
	require.NoError(b, env.FlushRedis(b.Context()))
	require.NoError(b, pkg.InitSnowflake(1))

	r := gin.New()
	r.DELETE("/conversation/delete", func(c *gin.Context) {
		c.Set("userID", int64(302))
		conversation_handlers.LeaveConversationHandler(c)
	})
	payload, _ := json.Marshal(conversation_models.LeaveConversationInput{ConversationID: 6402})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		seedConvBench(b, 6402, 301, 302)
		b.StartTimer()
		doConvBenchReq(b, r, http.MethodDelete, "/conversation/delete", payload)
	}
}
