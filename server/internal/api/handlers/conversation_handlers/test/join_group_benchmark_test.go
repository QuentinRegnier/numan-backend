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
	_ = test.SetupTestRedisTB(b)
	require.NoError(b, pkg.InitSnowflake(1))
	seedConvBench(b, 6401, 301, 0)

	ctx := context.Background()
	r := gin.New()
	var currentUID int64
	r.POST("/group/join", func(c *gin.Context) {
		c.Set("userID", currentUID)
		conversation_handlers.JoinGroupHandler(c)
	})
	payload, _ := json.Marshal(conversation_models.JoinGroupInput{ConversationID: 6401, Internal: true})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		currentUID = int64(5000 + i)
		require.NoError(b, redis.UsersLite.SetObject(ctx, currentUID, lite_models.UserLiteRequest{ID: currentUID, Username: "joiner"}))
		b.StartTimer()
		doConvBenchReq(b, r, http.MethodPost, "/group/join", payload)
	}
}
