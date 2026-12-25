package member_handlers_benchmark_test

import (
	"net/http"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/member_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/gin-gonic/gin"
)

func BenchmarkUpdateMemberSettingsHandler(b *testing.B) {
	gin.SetMode(gin.TestMode)
	env := test.SetupRealBenchEnvTB(b)
	_ = env.FlushRedis(b.Context())
	seedMemberBenchL1(b, 7112, 1001, 1002, variables.MemberRoleNormal)

	r := gin.New()
	r.PATCH("/conversation/settings", func(c *gin.Context) {
		c.Set("userID", int64(1002))
		member_handlers.UpdateMemberSettingsHandler(c)
	})
	payload := []byte(`{"conversation_id":7112,"is_muted":1,"media_auto_download":true}`)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		doMemberBenchReq(b, r, http.MethodPatch, "/conversation/settings", payload)
	}
}
