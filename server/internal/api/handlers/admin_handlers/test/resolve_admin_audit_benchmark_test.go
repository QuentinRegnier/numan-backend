package admin_handlers_benchmark_test

import (
	"context"
	"database/sql/driver"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/admin_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/admin_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/moderation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func BenchmarkResolveAdminAuditHandler(b *testing.B) {
	gin.SetMode(gin.TestMode)
	_ = test.SetupTestRedisTB(b)
	require.NoError(b, pkg.InitSnowflake(1))
	setupMockDBForBench(b, func(query string, args []driver.NamedValue) (driver.Rows, error) {
		return test.NewMockRows([]string{"archived"}, [][]driver.Value{{true}}), nil
	}, nil)

	r := gin.New()
	r.POST("/admin/moderation/audit/resolve", func(c *gin.Context) {
		c.Set("userID", int64(4001))
		c.Set("user_grade", variables.UserGradeAdmin)
		admin_handlers.ResolveAdminAuditHandler(c)
	})

	ctx := context.Background()
	superReportID := int64(909)
	superReport := &moderation_models.ModerationTicketRecord{
		ReportID:       superReportID,
		TargetType:     variables.ReportTargetUser,
		TargetID:       7009,
		TargetOwnerID:  7009,
		ReportOrigin:   variables.ReportOriginSystem,
		State:          variables.ReportStateEscalated,
		EscalationType: "blame_quota_audit",
		AuditBlameRecords: []moderation_models.BlameRecord{
			{ProposerModID: 3001, ValidatorModID: 3002},
			{ProposerModID: 3001, ValidatorModID: 3002},
			{ProposerModID: 3001, ValidatorModID: 3002},
		},
	}

	payload, err := json.Marshal(admin_models.ResolveAdminAuditInput{
		ReportID:  superReportID,
		Decision:  "validate",
		Rationale: "Infractions répétées confirmées par l'audit",
	})
	require.NoError(b, err)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		superReport.State = variables.ReportStateEscalated
		require.NoError(b, cache_service.SaveModerationTicket(ctx, superReport))
		require.NoError(b, cache_service.IndexTicketInModerationQueue(ctx, variables.ModerationQueueAdmin, superReportID, 100.0))
		b.StartTimer()
		doBenchJSONRequest(b, r, http.MethodPost, "/admin/moderation/audit/resolve", payload)
	}
}
