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

func BenchmarkCreateCommunityHandler(b *testing.B) {
	gin.SetMode(gin.TestMode)
	env := test.SetupRealBenchEnvTB(b)
	require.NoError(b, pkg.InitSnowflake(1))
	ctx := context.Background()
	require.NoError(b, env.FlushRedis(ctx))
	require.NoError(b, redis.UsersLite.SetObject(ctx, int64(101), lite_models.UserLiteRequest{ID: 101, Username: "mod", Grade: variables.UserGradeModerator, TrustScore: 0.90}))
	require.NoError(b, redis.UsersLite.SetObject(ctx, int64(102), lite_models.UserLiteRequest{ID: 102, Username: "owner", Grade: variables.UserGradeUser, TrustScore: 0.90}))

	r := gin.New()
	r.POST("/conversation/community/set", func(c *gin.Context) {
		c.Set("userID", int64(101))
		conversation_handlers.CreateCommunityHandler(c)
	})
	payload, _ := json.Marshal(conversation_models.CreateCommunityInput{Title: "Go FR", Lang: "fr", OwnerID: 102})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		doConvBenchReq(b, r, http.MethodPost, "/conversation/community/set", payload)
	}
}
