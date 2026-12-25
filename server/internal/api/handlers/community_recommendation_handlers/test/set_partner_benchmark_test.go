package community_recommendation_handlers_benchmark_test

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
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

func BenchmarkSetPartnerHandler(b *testing.B) {
	gin.SetMode(gin.TestMode)
	env := test.SetupRealBenchEnvTB(b)
	ctx := context.Background()
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	env.SeedRealDataset(b, ctx, ds)

	adminID := ds.Users[1].Lite.ID
	convID := ds.Conversations[0].ID
	require.NoError(b, redis.UsersLite.SetObject(ctx, adminID, lite_models.UserLiteRequest{ID: adminID, Username: "admin", Grade: variables.UserGradeAdmin}))
	conv := conversation_models.ConversationPayload{ID: convID, Type: variables.ConversationTypeCommunityPub, Title: "Numan Official", State: variables.ConversationStateActive, Lang: "fr"}
	require.NoError(b, object_cache_service.SetConversationInObjectCache(ctx, conv))
	require.NoError(b, redis.ConvMeta.SetObject(ctx, convID, service.ToConvLiteRequest(conv)))
	_, err := env.Postgres.ExecContext(ctx, `UPDATE messaging.conversations SET type = $1, lang = 'fr' WHERE id = $2`, variables.ConversationTypeCommunityPub, convID)
	require.NoError(b, err)

	r := gin.New()
	r.POST("/admin/communities/partner", func(c *gin.Context) {
		c.Set("userID", adminID)
		community_recommendation_handlers.SetPartnerHandler(c)
	})

	payload := []byte(fmt.Sprintf(`{"conversation_id":%d,"is_partner":true}`, convID))

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		req := httptest.NewRequest(http.MethodPost, "/admin/communities/partner", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
		}
	}
}
