package community_recommendation_handlers_benchmark_test

import (
	"bytes"
	"context"
	"database/sql/driver"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/community_recommendation_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/conversation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func BenchmarkPinCommunityHandler(b *testing.B) {
	gin.SetMode(gin.TestMode)
	_ = test.SetupTestRedisTB(b)
	ctx := context.Background()

	require.NoError(b, redis.UsersLite.SetObject(ctx, int64(1), lite_models.UserLiteRequest{ID: 1, Username: "admin", Grade: variables.UserGradeAdmin}))
	conv := conversation_models.ConversationPayload{ID: 4001, Type: variables.ConversationTypeCommunityPub, Title: "Numan Official", State: variables.ConversationStateActive, Lang: "fr"}
	require.NoError(b, object_cache_service.SetConversationInObjectCache(ctx, conv))
	require.NoError(b, redis.ConvMeta.SetObject(ctx, int64(4001), service.ToConvLiteRequest(conv)))

	_, cleanup := test.SetupMockDB(&testing.T{}, func(query string, args []driver.NamedValue) (driver.Rows, error) {
		if strings.Contains(query, "func_set_community_pin") {
			return test.NewMockRows([]string{"status_code", "conv_lang", "old_pin_slot", "displaced_conv_id"}, [][]driver.Value{{"OK", "fr", nil, nil}}), nil
		}
		return test.NewMockRows([]string{"id"}, nil), nil
	}, nil)
	b.Cleanup(cleanup)

	r := gin.New()
	r.POST("/admin/communities/pin", func(c *gin.Context) {
		c.Set("userID", int64(1))
		community_recommendation_handlers.PinCommunityHandler(c)
	})

	payload := []byte(`{"conversation_id":4001,"slot":1}`)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		req := httptest.NewRequest(http.MethodPost, "/admin/communities/pin", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
		}
	}
}
