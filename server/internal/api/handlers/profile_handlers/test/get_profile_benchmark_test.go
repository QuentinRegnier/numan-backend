package profile_handlers_benchmark_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/profile_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/comment_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/post_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/profile_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/user_settings_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func BenchmarkGetProfileHandler(b *testing.B) {
	gin.SetMode(gin.TestMode)
	env := test.SetupRealBenchEnvTB(b)
	ctx := context.Background()
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	env.SeedRealDataset(b, ctx, ds)
	userID := ds.PrimaryUserID
	now := domain.NowTime()
	nowMs := domain.TimeToMillis(now)

	require.NoError(b, cache_service.UpdateUserLiteInSpeedCache(ctx, lite_models.UserLiteRequest{ID: userID, Username: ds.Users[0].Lite.Username, Grade: variables.UserGradeUser, TrustScore: 0.90}))
	require.NoError(b, object_cache_service.SetUserSettings(ctx, user_settings_models.UserSettingsPayload{ID: userID, UserID: userID, CreatedAt: nowMs, UpdatedAt: nowMs}))
	require.NoError(b, object_cache_service.SetPostInObjectCache(ctx, post_models.PostPayload{
		ID: 5301, UserID: userID, Content: "Post profil", Visibility: variables.PostVisibilityAll, CommentCount: 1, CreatedAt: nowMs, UpdatedAt: nowMs,
	}))
	require.NoError(b, object_cache_service.SetCommentInObjectCache(ctx, comment_models.CommentPayload{
		ID: 53011, PostID: 5301, UserID: userID, Content: "Comment", CreatedAt: now.UTC().Format(time.RFC3339), UpdatedAt: now.UTC().Format(time.RFC3339),
	}))
	require.NoError(b, redis.PostComments.ZAdd(ctx, int64(5301), float64(nowMs), strconv.FormatInt(53011, 10)))
	require.NoError(b, redis.UserTimeline.ZAdd(ctx, userID, float64(nowMs), strconv.FormatInt(5301, 10)))
	require.NoError(b, redis.UserRepostsIndex.ZAdd(ctx, userID, 0, variables.UserRepostsEmptyMarker))

	r := gin.New()
	r.POST("/profile/get", func(c *gin.Context) {
		c.Set("userID", userID)
		profile_handlers.GetProfileHandler(c)
	})
	payload, _ := json.Marshal(profile_models.GetProfileInput{TargetID: userID, Limit: 1})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		req := httptest.NewRequest(http.MethodPost, "/profile/get", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
		}
	}
}
