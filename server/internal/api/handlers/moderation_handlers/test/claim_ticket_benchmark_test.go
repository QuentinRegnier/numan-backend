package moderation_handlers_benchmark_test

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/moderation_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/moderation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func BenchmarkClaimTicketHandler(b *testing.B) {
	gin.SetMode(gin.TestMode)
	env := test.SetupRealBenchEnvTB(b)
	ctx := context.Background()
	require.NoError(b, env.FlushRedis(ctx))

	r := gin.New()
	r.POST("/moderation/tickets/claim", func(c *gin.Context) {
		c.Set("userID", int64(3001))
		moderation_handlers.ClaimTicketHandler(c)
	})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		ticketID := int64(9000 + i)
		payload, _ := json.Marshal(moderation_models.ClaimTicketInput{ReportID: ticketID})
		require.NoError(b, cache_service.SaveModerationTicket(ctx, &moderation_models.ModerationTicketRecord{
			ReportID: ticketID, TargetType: variables.ReportTargetPost, TargetID: 101, State: variables.ReportStatePending, PriorityScore: 20.0,
		}))
		require.NoError(b, cache_service.IndexTicketInModerationQueue(ctx, variables.ModerationQueueActive, ticketID, 20.0))
		b.StartTimer()
		doModBenchReq(b, r, http.MethodPost, "/moderation/tickets/claim", payload)
	}
}
