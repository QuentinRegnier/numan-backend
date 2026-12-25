package moderation_handlers_benchmark_test

import (
	"context"
	"net/http"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/moderation_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/post_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func BenchmarkModBatchLikeHandler(b *testing.B) {
	gin.SetMode(gin.TestMode)
	env := test.SetupRealBenchEnvTB(b)
	require.NoError(b, pkg.InitSnowflake(1))
	ctx := context.Background()
	require.NoError(b, env.FlushRedis(ctx))
	now := domain.NowMillis()
	require.NoError(b, redis.UsersLite.SetObject(ctx, int64(3001), lite_models.UserLiteRequest{ID: 3001, Username: "mod_1", Grade: variables.UserGradeModerator, TrustScore: 0.90}))
	require.NoError(b, object_cache_service.SetPostInObjectCache(ctx, post_models.PostPayload{
		ID: 5501, UserID: 2001, Content: "Post mod batch like", Visibility: variables.PostVisibilityAll, CreatedAt: now, UpdatedAt: now,
	}))

	r := gin.New()
	r.POST("/moderation/batch-like", func(c *gin.Context) {
		c.Set("userID", int64(3001))
		c.Set("user_grade", variables.UserGradeModerator)
		moderation_handlers.ModBatchLikeHandler(c)
	})
	payload := []byte(`{"author_user_ids":[101,102,103],"reason":"Validation de publications remarquables"}`)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		doModBenchReq(b, r, http.MethodPost, "/moderation/batch-like", payload)
	}
}
