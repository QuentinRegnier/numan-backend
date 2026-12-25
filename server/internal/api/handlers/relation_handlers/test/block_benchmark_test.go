package relation_handlers_benchmark_test

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/relation_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/user_settings_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func seedRelBench(b *testing.B) *gin.Engine {
	b.Helper()
	gin.SetMode(gin.TestMode)
	env := test.SetupRealBenchEnvTB(b)
	require.NoError(b, pkg.InitSnowflake(1))
	ctx := context.Background()
	_ = env.FlushRedis(ctx)
	now := domain.NowMillis()
	for _, uid := range []int64{1001, 2002} {
		require.NoError(b, cache_service.UpdateUserLiteInSpeedCache(ctx, lite_models.UserLiteRequest{ID: uid, Username: "user", Grade: variables.UserGradeUser, TrustScore: 0.90}))
		require.NoError(b, object_cache_service.SetUserSettings(ctx, user_settings_models.UserSettingsPayload{ID: uid, UserID: uid, CreatedAt: now, UpdatedAt: now}))
	}
	r := gin.New()
	r.Use(func(c *gin.Context) { c.Set("userID", int64(1001)); c.Next() })
	r.POST("/block/set", relation_handlers.BlockHandler)
	r.DELETE("/block/delete", relation_handlers.UnBlockHandler)
	r.POST("/follow/set", relation_handlers.FollowHandler)
	r.DELETE("/follow/delete", relation_handlers.UnFollowHandler)
	r.POST("/friend/set", relation_handlers.FriendHandler)
	r.DELETE("/friend/delete", relation_handlers.UnFriendHandler)
	r.POST("/block/get", relation_handlers.GetBlockedUsersHandler)
	r.POST("/follow/get", relation_handlers.GetFollowersHandler)
	r.POST("/friend/get", relation_handlers.GetFriendsHandler)
	return r
}

func seedPopulatedRelations(b *testing.B, ownerID int64, state int, count int) {
	b.Helper()
	ctx := context.Background()
	now := domain.NowMillis()
	for i := 0; i < count; i++ {
		uid := int64(3000 + i)
		require.NoError(b, cache_service.UpdateUserLiteInSpeedCache(ctx, lite_models.UserLiteRequest{
			ID:         uid,
			Username:   "user",
			Grade:      variables.UserGradeUser,
			TrustScore: 0.90,
		}))
		ts := now - int64(i)
		if state == variables.RelationStateBlocked {
			// Outgoing blocked: ownerID blocked uid
			require.NoError(b, cache_service.UpdateRelationState(ctx, uid, ownerID, state, ts))
		} else {
			// Incoming follow/friend: uid -> ownerID
			require.NoError(b, cache_service.UpdateRelationState(ctx, ownerID, uid, state, ts))
			// Also populate caller(1001) -> uid so ViewerRelationState hits L1
			require.NoError(b, cache_service.UpdateRelationState(ctx, uid, 1001, variables.RelationStateFollow, ts))
		}
	}
}

func doRelBenchReq(b *testing.B, r *gin.Engine, method, path string, payload []byte) {
	b.Helper()
	req := httptest.NewRequest(method, path, bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code < 200 || w.Code >= 300 {
		b.Fatalf("expected 2xx for %s %s, got %d: %s", method, path, w.Code, w.Body.String())
	}
}

func BenchmarkBlockHandler(b *testing.B) {
	r := seedRelBench(b)
	payload := []byte(`{"target_id":2002}`)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		doRelBenchReq(b, r, http.MethodPost, "/block/set", payload)
	}
}

func BenchmarkUnBlockHandler(b *testing.B) {
	r := seedRelBench(b)
	payload := []byte(`{"target_id":2002}`)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		doRelBenchReq(b, r, http.MethodPost, "/block/set", payload)
		b.StartTimer()
		doRelBenchReq(b, r, http.MethodDelete, "/block/delete", payload)
	}
}
