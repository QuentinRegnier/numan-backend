package community_recommendation_handlers_benchmark_test

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/community_recommendation_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/conversation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/repository/redis"
	"github.com/QuentinRegnier/numan-backend/server/internal/service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service/object_cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func BenchmarkGetCommunityRecommendationsHandler(b *testing.B) {
	gin.SetMode(gin.TestMode)
	_ = test.SetupTestRedisTB(b)
	ctx := context.Background()

	conv := conversation_models.ConversationPayload{
		ID: 3001, Type: variables.ConversationTypeCommunityPub, Title: "Go France",
		Description: "Communauté Go FR", State: variables.ConversationStateActive, Lang: "fr", IsPartner: true,
	}
	require.NoError(b, object_cache_service.SetConversationInObjectCache(ctx, conv))
	require.NoError(b, redis.ConvMeta.SetObject(ctx, int64(3001), service.ToConvLiteRequest(conv)))
	require.NoError(b, cache_service.ReplaceRankedCommunitiesByLang(ctx, "fr", []cache_service.RankedCommunityEntry{
		{ConversationID: 3001, Score: 12.5},
	}))

	r := gin.New()
	r.POST("/communities/recommendations", func(c *gin.Context) {
		c.Set("userID", int64(42))
		community_recommendation_handlers.GetCommunityRecommendationsHandler(c)
	})

	payload := []byte(`{"lang":"fr","limit":10}`)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		req := httptest.NewRequest(http.MethodPost, "/communities/recommendations", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
		}
	}
}
