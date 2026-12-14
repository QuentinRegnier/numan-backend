package admin_handlers_benchmark_test

import (
	"database/sql/driver"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/admin_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/compliance_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/moderation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func BenchmarkCreateLegalHoldHandler(b *testing.B) {
	gin.SetMode(gin.TestMode)
	_ = test.SetupTestRedisTB(b)
	setupMockDBForBench(b, func(query string, args []driver.NamedValue) (driver.Rows, error) {
		return test.NewMockRows([]string{"id"}, nil), nil
	}, func(query string, args []driver.NamedValue) (driver.Result, error) {
		return driver.RowsAffected(1), nil
	})

	r := gin.New()
	r.POST("/admin/gdpr/legal-hold", func(c *gin.Context) {
		c.Set("userID", int64(9001))
		admin_handlers.CreateLegalHoldHandler(c)
	})

	payload, err := json.Marshal(moderation_models.CreateLegalHoldInput{
		TargetType: compliance_models.LegalHoldTargetPost,
		TargetID:   5001,
		Reason:     "Réquisition Parquet",
		CaseRef:    "REQ-2026-5001",
	})
	require.NoError(b, err)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		doBenchJSONRequest(b, r, http.MethodPost, "/admin/gdpr/legal-hold", payload)
	}
}

func BenchmarkReleaseLegalHoldHandler(b *testing.B) {
	gin.SetMode(gin.TestMode)
	_ = test.SetupTestRedisTB(b)
	setupMockDBForBench(b, func(query string, args []driver.NamedValue) (driver.Rows, error) {
		if strings.Contains(query, "UPDATE moderation.legal_holds") {
			return test.NewMockRows([]string{"vault_media_paths"}, [][]driver.Value{{`{}`}}), nil
		}
		return test.NewMockRows([]string{"id"}, nil), nil
	}, func(query string, args []driver.NamedValue) (driver.Result, error) {
		return driver.RowsAffected(1), nil
	})

	r := gin.New()
	r.POST("/admin/gdpr/legal-hold/release", func(c *gin.Context) {
		c.Set("userID", int64(9001))
		admin_handlers.ReleaseLegalHoldHandler(c)
	})

	payload, err := json.Marshal(moderation_models.ReleaseLegalHoldInput{
		HoldID:        999,
		LegalBasisRef: "MAINLEVEE-2026-5001",
	})
	require.NoError(b, err)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		doBenchJSONRequest(b, r, http.MethodPost, "/admin/gdpr/legal-hold/release", payload)
	}
}
