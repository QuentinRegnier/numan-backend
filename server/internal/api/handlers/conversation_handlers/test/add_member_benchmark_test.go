package conversation_handlers_benchmark_test

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/conversation_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/conversation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func BenchmarkAddMemberHandler(b *testing.B) {
	gin.SetMode(gin.TestMode)
	env := test.SetupRealBenchEnvTB(b)
	require.NoError(b, env.FlushRedis(context.Background()))
	require.NoError(b, pkg.InitSnowflake(1))
	seedConvBench(b, 6201, 301, 0)
	require.NoError(b, redis.UsersLite.SetObject(context.Background(), int64(303), lite_models.UserLiteRequest{ID: 303, Username: "new_member"}))

	r := gin.New()
	r.POST("/group/user/set", func(c *gin.Context) {
		c.Set("userID", int64(301))
		conversation_handlers.AddMemberHandler(c)
	})
	payload, _ := json.Marshal(conversation_models.AddMemberInput{ConversationID: 6201, ParticipantIDs: []int64{303}})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		doConvBenchReq(b, r, http.MethodPost, "/group/user/set", payload)
	}
}
