package admin_handlers_benchmark_test

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/admin_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/compliance_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/moderation_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func BenchmarkGeneratePHAROSPackageHandler(b *testing.B) {
	gin.SetMode(gin.TestMode)
	env := test.SetupRealBenchEnvTB(b)
	ctx := context.Background()
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	env.SeedRealDataset(b, ctx, ds)

	r := gin.New()
	r.POST("/admin/moderation/pharos-package", func(c *gin.Context) {
		c.Set("userID", int64(9001))
		admin_handlers.GeneratePHAROSPackageHandler(c)
	})

	payload, err := json.Marshal(moderation_models.PHAROSPackageInput{
		TargetType:    compliance_models.LegalHoldTargetPost,
		TargetID:      5001,
		LegalBasisRef: "PHAROS-2026-5001",
	})
	require.NoError(b, err)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		doBenchJSONRequest(b, r, http.MethodPost, "/admin/moderation/pharos-package", payload)
	}
}
