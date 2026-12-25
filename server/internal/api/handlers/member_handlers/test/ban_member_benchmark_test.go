package member_handlers_benchmark_test

import (
	"net/http"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/member_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func BenchmarkBanMemberHandler(b *testing.B) {
	gin.SetMode(gin.TestMode)
	env := test.SetupRealBenchEnvTB(b)
	_ = env.FlushRedis(b.Context())
	require.NoError(b, pkg.InitSnowflake(1))

	r := gin.New()
	r.DELETE("/group/user/ban/set", func(c *gin.Context) {
		c.Set("userID", int64(1001))
		member_handlers.BanMemberHandler(c)
	})
	payload := []byte(`{"conversation_id":7102,"target_user_id":1002}`)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		seedMemberBenchL1(b, 7102, 1001, 1002, variables.MemberRoleNormal)
		b.StartTimer()
		doMemberBenchReq(b, r, http.MethodDelete, "/group/user/ban/set", payload)
	}
}
