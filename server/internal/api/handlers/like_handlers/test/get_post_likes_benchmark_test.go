package like_handlers_benchmark_test

import (
	"bytes"
	"context"
	"database/sql/driver"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/like_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/like_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/post_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func BenchmarkGetPostLikesHandler(b *testing.B) {
	gin.SetMode(gin.TestMode)
	_ = test.SetupTestRedisTB(b)
	ctx := context.Background()
	nowMs := domain.NowMillis()

	require.NoError(b, cache_service.UpdateUserLiteInSpeedCache(ctx, lite_models.UserLiteRequest{ID: 1001, Username: "like_author", Grade: variables.UserGradeUser}))
	require.NoError(b, object_cache_service.SetPostInObjectCache(ctx, post_models.PostPayload{
		ID: 5101, UserID: 1001, Content: "Post bench", Visibility: variables.PostVisibilityAll, CreatedAt: nowMs, UpdatedAt: nowMs,
	}))
	_, cleanup := test.SetupMockDB(&testing.T{}, func(query string, args []driver.NamedValue) (driver.Rows, error) {
		return test.NewMockRows([]string{"id"}, nil), nil
	}, nil)
	b.Cleanup(cleanup)

	r := gin.New()
	r.POST("/like/post/get", func(c *gin.Context) {
		c.Set("userID", int64(1001))
		like_handlers.GetPostLikesHandler(c)
	})
	payload, _ := json.Marshal(like_models.GetPostLikesInput{PostID: 5101, Limit: 20, Offset: 0})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		req := httptest.NewRequest(http.MethodPost, "/like/post/get", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
		}
	}
}
