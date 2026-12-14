package relation_handlers_test

import (
	"context"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/relation_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/user_settings_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func setupRelationTestRouter(callerID any) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	if callerID != nil {
		r.Use(func(c *gin.Context) {
			c.Set("userID", callerID)
			c.Next()
		})
	}
	r.POST("/follow/set", relation_handlers.FollowHandler)
	r.POST("/follow/get", relation_handlers.GetFollowersHandler)
	r.DELETE("/follow/delete", relation_handlers.UnFollowHandler)
	r.POST("/friend/set", relation_handlers.FriendHandler)
	r.POST("/friend/get", relation_handlers.GetFriendsHandler)
	r.DELETE("/friend/delete", relation_handlers.UnFriendHandler)
	r.POST("/block/set", relation_handlers.BlockHandler)
	r.POST("/block/get", relation_handlers.GetBlockedUsersHandler)
	r.DELETE("/block/delete", relation_handlers.UnBlockHandler)
	return r
}

func seedRelationUsersL1(t testing.TB, u1, u2 int64) {
	t.Helper()
	ctx := context.Background()
	now := domain.NowMillis()
	require.NoError(t, cache_service.UpdateUserLiteInSpeedCache(ctx, lite_models.UserLiteRequest{ID: u1, Username: "user_one", Grade: variables.UserGradeUser, TrustScore: 0.90}))
	require.NoError(t, cache_service.UpdateUserLiteInSpeedCache(ctx, lite_models.UserLiteRequest{ID: u2, Username: "user_two", Grade: variables.UserGradeUser, TrustScore: 0.90}))
	require.NoError(t, object_cache_service.SetUserSettings(ctx, user_settings_models.UserSettingsPayload{ID: u1, UserID: u1, CreatedAt: now, UpdatedAt: now}))
	require.NoError(t, object_cache_service.SetUserSettings(ctx, user_settings_models.UserSettingsPayload{ID: u2, UserID: u2, CreatedAt: now, UpdatedAt: now}))
}
