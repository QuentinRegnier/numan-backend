package member_handlers_benchmark_test

import (
	"net/http"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/member_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/gin-gonic/gin"
)

func BenchmarkGetConversationMembersHandler(b *testing.B) {
	gin.SetMode(gin.TestMode)
	env := test.SetupRealBenchEnvTB(b)
	_ = env.FlushRedis(b.Context())
	seedMemberBenchL1(b, 7106, 1001, 1002, variables.MemberRoleNormal)

	r := gin.New()
	r.POST("/conversation/members/get", func(c *gin.Context) {
		c.Set("userID", int64(1001))
		member_handlers.GetConversationMembersHandler(c)
	})
	payload := []byte(`{"conversation_id":7106,"limit":20,"offset":0}`)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		doMemberBenchReq(b, r, http.MethodPost, "/conversation/members/get", payload)
	}
}
