package profile_handlers_benchmark_test

import (
	"bytes"
	"context"
	"database/sql/driver"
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
	_ = test.SetupTestRedisTB(b)
	ctx := context.Background()
	now := domain.NowTime()
	nowMs := domain.TimeToMillis(now)

	require.NoError(b, cache_service.UpdateUserLiteInSpeedCache(ctx, lite_models.UserLiteRequest{ID: 1001, Username: "alice", Grade: variables.UserGradeUser, TrustScore: 0.90}))
	require.NoError(b, object_cache_service.SetUserSettings(ctx, user_settings_models.UserSettingsPayload{ID: 1001, UserID: 1001, CreatedAt: nowMs, UpdatedAt: nowMs}))
	require.NoError(b, object_cache_service.SetPostInObjectCache(ctx, post_models.PostPayload{
		ID: 5301, UserID: 1001, Content: "Post profil", Visibility: variables.PostVisibilityAll, CommentCount: 1, CreatedAt: nowMs, UpdatedAt: nowMs,
	}))
	require.NoError(b, object_cache_service.SetCommentInObjectCache(ctx, comment_models.CommentPayload{
		ID: 53011, PostID: 5301, UserID: 1001, Content: "Comment", CreatedAt: now.UTC().Format(time.RFC3339), UpdatedAt: now.UTC().Format(time.RFC3339),
	}))
	require.NoError(b, redis.PostComments.ZAdd(ctx, int64(5301), float64(nowMs), strconv.FormatInt(53011, 10)))
	require.NoError(b, redis.UserTimeline.ZAdd(ctx, int64(1001), float64(nowMs), strconv.FormatInt(5301, 10)))
	require.NoError(b, redis.UserRepostsIndex.ZAdd(ctx, int64(1001), 0, variables.UserRepostsEmptyMarker))

	_, cleanup := test.SetupMockDB(&testing.T{}, func(query string, args []driver.NamedValue) (driver.Rows, error) {
		return test.NewMockRows(
			[]string{
				"id", "username", "email", "email_verified", "phone", "phone_verified",
				"password_hash", "first_name", "last_name", "birthdate", "sex", "bio",
				"profile_picture_id", "grade", "location", "school", "work", "badges",
				"desactivated", "banned", "ban_reason", "ban_expires_at", "created_at", "updated_at",
				"two_factor_enabled", "two_factor_method", "totp_secret", "trust_score", "last_infraction_at",
			},
			[][]driver.Value{{
				int64(1001), "alice", "alice@numan.app", true, "+33612345678", true,
				"hash", "Alice", "Dupont", "2000-01-01T00:00:00Z", 1, "Bio",
				nil, 0, "Paris", nil, nil, "{}",
				false, false, nil, nil, now, now,
				false, 0, nil, 0.90, int64(0),
			}},
		), nil
	}, nil)
	b.Cleanup(cleanup)

	r := gin.New()
	r.POST("/profile/get", func(c *gin.Context) {
		c.Set("userID", int64(1001))
		profile_handlers.GetProfileHandler(c)
	})
	payload, _ := json.Marshal(profile_models.GetProfileInput{TargetID: 1001, Limit: 1})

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
