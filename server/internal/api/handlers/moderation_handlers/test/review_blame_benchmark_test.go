package moderation_handlers_benchmark_test

import (
	"context"
	"database/sql/driver"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/moderation_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/moderation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func BenchmarkReviewBlameHandler(b *testing.B) {
	gin.SetMode(gin.TestMode)
	_ = test.SetupTestRedisTB(b)
	require.NoError(b, pkg.InitSnowflake(1))
	_, cleanup := test.SetupMockDB(&testing.T{}, func(query string, args []driver.NamedValue) (driver.Rows, error) {
		return test.NewMockRows([]string{"archived"}, [][]driver.Value{{true}}), nil
	}, nil)
	b.Cleanup(cleanup)

	ctx := context.Background()
	r := gin.New()
	r.POST("/moderation/tickets/blame/review", func(c *gin.Context) {
		c.Set("userID", int64(3002))
		c.Set("user_grade", variables.UserGradeModerator)
		moderation_handlers.ReviewBlameHandler(c)
	})

	ticketID := int64(906)
	payload, _ := json.Marshal(moderation_models.ReviewBlameInput{ReportID: ticketID, Decision: "validate", Rationale: "Confirmé"})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		require.NoError(b, cache_service.SaveModerationTicket(ctx, &moderation_models.ModerationTicketRecord{
			ReportID: ticketID, TargetType: variables.ReportTargetPost, TargetID: 106, TargetOwnerID: 7006,
			State: variables.ReportStatePendingPeerReview, ProposerModID: 3001, ProposerPseudonym: "mod_anon_3001",
			BlameMotivation: "Infraction avérée", PriorityScore: 30.0,
		}))
		require.NoError(b, cache_service.IndexTicketInModerationQueue(ctx, variables.ModerationQueuePeerReview, ticketID, 30.0))
		b.StartTimer()
		doModBenchReq(b, r, http.MethodPost, "/moderation/tickets/blame/review", payload)
	}
}
