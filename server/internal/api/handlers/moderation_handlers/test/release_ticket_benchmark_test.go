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

func BenchmarkReleaseTicketHandler(b *testing.B) {
	gin.SetMode(gin.TestMode)
	env := test.SetupRealBenchEnvTB(b)
	ctx := context.Background()
	require.NoError(b, env.FlushRedis(ctx))

	r := gin.New()
	r.POST("/moderation/tickets/release", func(c *gin.Context) {
		c.Set("userID", int64(3001))
		moderation_handlers.ReleaseTicketHandler(c)
	})

	ticketID := int64(902)
	payload, _ := json.Marshal(moderation_models.ReleaseTicketInput{ReportID: ticketID})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		require.NoError(b, cache_service.SaveModerationTicket(ctx, &moderation_models.ModerationTicketRecord{
			ReportID: ticketID, TargetType: variables.ReportTargetPost, TargetID: 102,
			State: variables.ReportStateInProgress, ClaimedByModID: 3001, PriorityScore: 20.0,
		}))
		b.StartTimer()
		doModBenchReq(b, r, http.MethodPost, "/moderation/tickets/release", payload)
	}
}
