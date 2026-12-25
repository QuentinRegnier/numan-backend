package member_handlers_benchmark_test

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/member_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/member_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func BenchmarkMuteMemberHandler(b *testing.B) {
	gin.SetMode(gin.TestMode)
	env := test.SetupRealBenchEnvTB(b)
	_ = env.FlushRedis(b.Context())
	require.NoError(b, pkg.InitSnowflake(1))
	seedMemberBenchL1(b, 7108, 1001, 1002, variables.MemberRoleNormal)

	r := gin.New()
	r.POST("/conversations/members/mute", func(c *gin.Context) {
		c.Set("userID", int64(1001))
		member_handlers.MuteMemberHandler(c)
	})
	payload, _ := json.Marshal(member_models.MuteMemberInput{
		ConversationID:  7108,
		TargetUserID:    1002,
		RestrictedUntil: domain.NowMillis() + int64(time.Hour/time.Millisecond),
	})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		doMemberBenchReq(b, r, http.MethodPost, "/conversations/members/mute", payload)
	}
}
