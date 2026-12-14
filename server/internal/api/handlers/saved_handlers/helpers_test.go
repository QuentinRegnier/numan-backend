package saved_handlers_test

import (
	"bytes"
	"context"
	"database/sql/driver"
	"encoding/json"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/saved_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/comment_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/post_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func setupSavedTestEnv(t *testing.T) (*gin.Engine, *test.FakeRedisServer) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	_ = pkg.InitSnowflake(1)

	fakeRedis := test.SetupTestRedis(t)
	_, dbCleanup := test.SetupMockDB(t, func(query string, args []driver.NamedValue) (driver.Rows, error) {
		return test.NewMockRows([]string{"id", "user_id", "post_id", "created_at"}, nil), nil
	}, nil)
	t.Cleanup(dbCleanup)

	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("trace_id", "trace-saved-test")
		if uid := c.GetHeader("X-Test-UserID"); uid != "" {
			if uid == "invalid" {
				c.Set("userID", "not-a-number")
			} else {
				var id int64
				if err := json.Unmarshal([]byte(uid), &id); err == nil {
					c.Set("userID", id)
				}
			}
		}
		c.Next()
	})

	r.POST("/saved/get", saved_handlers.GetSavedPostsHandler)
	r.POST("/saved/set", saved_handlers.SavePostHandler)
	r.DELETE("/saved/delete", saved_handlers.UnsavePostHandler)

	return r, fakeRedis
}

func seedSavedPostAndUser(t *testing.T, userID, authorID, postID int64) {
	t.Helper()
	ctx := context.Background()
	now := domain.NowTime().UTC()
	nowMs := domain.TimeToMillis(now)

	require.NoError(t, cache_service.UpdateUserLiteInSpeedCache(ctx, lite_models.UserLiteRequest{
		ID: userID, Username: "saver", Grade: variables.UserGradeUser, TrustScore: 0.90,
	}))
	require.NoError(t, cache_service.UpdateUserLiteInSpeedCache(ctx, lite_models.UserLiteRequest{
		ID: authorID, Username: "author", Grade: variables.UserGradeUser, TrustScore: 0.90,
	}))

	commentID := postID*10 + 1
	require.NoError(t, object_cache_service.SetPostInObjectCache(ctx, post_models.PostPayload{
		ID:           postID,
		UserID:       authorID,
		Content:      "Saved post content",
		Visibility:   variables.PostVisibilityAll,
		CommentCount: 1,
		CreatedAt:    nowMs,
		UpdatedAt:    nowMs,
	}))
	require.NoError(t, object_cache_service.SetCommentInObjectCache(ctx, comment_models.CommentPayload{
		ID:        commentID,
		PostID:    postID,
		UserID:    authorID,
		Content:   "First comment",
		CreatedAt: now.Format(time.RFC3339),
		UpdatedAt: now.Format(time.RFC3339),
	}))
	require.NoError(t, redis.PostComments.ZAdd(ctx, postID, float64(nowMs), strconv.FormatInt(commentID, 10)))
}

func performSavedRequest(r *gin.Engine, method, path string, userID string, body any) *httptest.ResponseRecorder {
	var buf bytes.Buffer
	if body != nil {
		if s, ok := body.(string); ok {
			buf.WriteString(s)
		} else {
			_ = json.NewEncoder(&buf).Encode(body)
		}
	}
	req := httptest.NewRequest(method, path, &buf)
	req.Header.Set("Content-Type", "application/json")
	if userID != "" {
		req.Header.Set("X-Test-UserID", userID)
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}
