package community_recommendation_handlers_benchmark_test

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/community_recommendation_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/conversation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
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
	env := test.SetupRealBenchEnvTB(b)
	ctx := context.Background()
	require.NoError(b, env.FlushRedis(ctx))

	const (
		callerID       int64 = 42
		numCommunities       = 200
		baseConvID     int64 = 3001
		numFriends           = 50
		baseFriendID   int64 = 10001
	)

	// 1. Peupler 200 communautés publiques actives (ZSET classé + ConvMeta + SpeedCommunity + Object Cache)
	ranked := make([]cache_service.RankedCommunityEntry, 0, numCommunities)
	convMetas := make(map[int64]any, numCommunities)
	speedComms := make(map[int64]any, numCommunities)
	for i := 0; i < numCommunities; i++ {
		convID := baseConvID + int64(i)
		title := fmt.Sprintf("Communauté Go FR #%d", i+1)
		desc := "Communauté publique active pour benchmark réaliste"
		conv := conversation_models.ConversationPayload{
			ID:          convID,
			Type:        variables.ConversationTypeCommunityPub,
			Title:       title,
			Description: desc,
			State:       variables.ConversationStateActive,
			Lang:        "fr",
			IsPartner:   i%10 == 0,
		}
		convMetas[convID] = service.ToConvLiteRequest(conv)
		speedComms[convID] = lite_models.CommunityLiteRequest{
			ID:          convID,
			Name:        title,
			Description: desc,
			MemberCount: 50 + i*7,
		}
		// Garder quelques objets en Object Cache pour le réalisme
		if i < 20 {
			require.NoError(b, object_cache_service.SetConversationInObjectCache(ctx, conv))
		}
		ranked = append(ranked, cache_service.RankedCommunityEntry{
			ConversationID: convID,
			Score:          float64(numCommunities-i) * 1.35,
		})
	}
	require.NoError(b, redis.ConvMeta.SetMany(ctx, convMetas))
	require.NoError(b, redis.SpeedCommunity.SetMany(ctx, speedComms))
	require.NoError(b, cache_service.ReplaceRankedCommunitiesByLang(ctx, "fr", ranked))

	// 2. Peupler 3 slots épinglés administrativement (slots 1, 3 et 10)
	require.NoError(b, cache_service.ReplaceCommunityPinsByLang(ctx, "fr", map[int]int64{
		1:  baseConvID + 150,
		3:  baseConvID + 180,
		10: baseConvID + 199,
	}))

	// 3. Peupler 50 amis directs (25 in:2, 25 out:2) membres chacun de 5 communautés publiques
	inKey := fmt.Sprintf("in:%d:%d", variables.RelationStateFriend, callerID)
	outKey := fmt.Sprintf("out:%d:%d", variables.RelationStateFriend, callerID)
	for i := 0; i < numFriends; i++ {
		friendID := baseFriendID + int64(i)
		friendStr := strconv.FormatInt(friendID, 10)
		if i < numFriends/2 {
			require.NoError(b, redis.SpeedRelationsIndex.ZAdd(ctx, inKey, float64(1000+i), friendStr))
		} else {
			require.NoError(b, redis.SpeedRelationsIndex.ZAdd(ctx, outKey, float64(1000+i), friendStr))
		}
		members := make([]any, 5)
		for k := 0; k < 5; k++ {
			targetConvID := baseConvID + int64((i*3+k*17)%numCommunities)
			members[k] = strconv.FormatInt(targetConvID, 10)
		}
		require.NoError(b, redis.UserPublicComms.SAdd(ctx, friendID, members...))
	}

	r := gin.New()
	r.POST("/communities/recommendations", func(c *gin.Context) {
		c.Set("userID", callerID)
		community_recommendation_handlers.GetCommunityRecommendationsHandler(c)
	})

	payload := []byte(`{"lang":"fr","limit":20,"offset":0}`)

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
