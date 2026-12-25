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

func BenchmarkJoinGroupHandler(b *testing.B) {
	gin.SetMode(gin.TestMode)
	env := test.SetupRealBenchEnvTB(b)
	require.NoError(b, pkg.InitSnowflake(1))

	ctx := context.Background()
	require.NoError(b, env.FlushRedis(ctx))
	r := gin.New()
	var currentUID int64
	r.POST("/group/join", func(c *gin.Context) {
		c.Set("userID", currentUID)
		conversation_handlers.JoinGroupHandler(c)
	})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		convID := int64(640100 + i)
		currentUID = int64(500000 + i)
		seedConvBench(b, convID, 301, 0)
		require.NoError(b, redis.UsersLite.SetObject(ctx, currentUID, lite_models.UserLiteRequest{ID: currentUID, Username: "joiner"}))
		payload, _ := json.Marshal(conversation_models.JoinGroupInput{ConversationID: convID, Internal: true})
		b.StartTimer()
		doConvBenchReq(b, r, http.MethodPost, "/group/join", payload)
	}
}
