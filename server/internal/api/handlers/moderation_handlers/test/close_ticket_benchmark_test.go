package moderation_handlers_benchmark_test

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/moderation_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/moderation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func BenchmarkCloseTicketHandler(b *testing.B) {
	gin.SetMode(gin.TestMode)
	env := test.SetupRealBenchEnvTB(b)
	require.NoError(b, pkg.InitSnowflake(1))
	ctx := context.Background()
	require.NoError(b, env.FlushRedis(ctx))

	r := gin.New()
	r.POST("/moderation/tickets/close", func(c *gin.Context) {
		c.Set("userID", int64(3001))
		moderation_handlers.CloseTicketHandler(c)
	})

	ticketID := int64(7001)
	payload, _ := json.Marshal(moderation_models.CloseTicketInput{ReportID: ticketID, IsDismiss: true, Rationale: "Signalement abusif sans fondement réel."})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		now := domain.NowMillis()
		require.NoError(b, cache_service.SaveModerationTicket(ctx, &moderation_models.ModerationTicketRecord{
			ReportID: ticketID, TargetType: variables.ReportTargetPost, TargetID: 101,
			State: variables.ReportStateInProgress, ClaimedByModID: 3001, ReporterIDs: []int64{8001}, CreatedAt: now, UpdatedAt: now,
		}))
		b.StartTimer()
		doModBenchReq(b, r, http.MethodPost, "/moderation/tickets/close", payload)
	}
}
