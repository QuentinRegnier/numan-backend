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
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func BenchmarkCreateConversationHandler(b *testing.B) {
	gin.SetMode(gin.TestMode)
	env := test.SetupRealBenchEnvTB(b)
	require.NoError(b, pkg.InitSnowflake(1))
	ctx := context.Background()
	require.NoError(b, env.FlushRedis(ctx))
	require.NoError(b, redis.UsersLite.SetObject(ctx, int64(201), lite_models.UserLiteRequest{ID: 201, Username: "alice", TrustScore: 0.90}))
	require.NoError(b, redis.UsersLite.SetObject(ctx, int64(202), lite_models.UserLiteRequest{ID: 202, Username: "bob", TrustScore: 0.90}))

	r := gin.New()
	r.POST("/conversation/set", func(c *gin.Context) {
		c.Set("userID", int64(201))
		conversation_handlers.CreateConversationHandler(c)
	})
	payload, _ := json.Marshal(conversation_models.CreateConversationInput{
		Type: variables.ConversationTypeGroup, Title: "Team Numan", ParticipantIDs: []int64{202},
	})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		doConvBenchReq(b, r, http.MethodPost, "/conversation/set", payload)
	}
}
