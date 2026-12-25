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

func BenchmarkCreateLegalHoldHandler(b *testing.B) {
	gin.SetMode(gin.TestMode)
	env := test.SetupRealBenchEnvTB(b)
	ctx := context.Background()
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	env.SeedRealDataset(b, ctx, ds)

	r := gin.New()
	r.POST("/admin/gdpr/legal-hold", func(c *gin.Context) {
		c.Set("userID", ds.PrimaryUserID)
		admin_handlers.CreateLegalHoldHandler(c)
	})

	payload, err := json.Marshal(moderation_models.CreateLegalHoldInput{
		TargetType: compliance_models.LegalHoldTargetPost,
		TargetID:   ds.Posts[0].ID,
		Reason:     "Réquisition Parquet",
		CaseRef:    "REQ-2026-5001",
	})
	require.NoError(b, err)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		_, _ = env.Postgres.ExecContext(ctx, `DELETE FROM moderation.legal_holds WHERE target_id = $1`, ds.Posts[0].ID)
		b.StartTimer()
		doBenchJSONRequest(b, r, http.MethodPost, "/admin/gdpr/legal-hold", payload)
	}
}

func BenchmarkReleaseLegalHoldHandler(b *testing.B) {
	gin.SetMode(gin.TestMode)
	env := test.SetupRealBenchEnvTB(b)
	ctx := context.Background()
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	env.SeedRealDataset(b, ctx, ds)

	_, _ = env.Postgres.ExecContext(ctx, `DELETE FROM moderation.legal_holds`)
	_, err := env.Postgres.ExecContext(ctx, `
		INSERT INTO moderation.legal_holds (id, target_type, target_id, post_id, reason, case_ref, created_by, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		ON CONFLICT (id) DO UPDATE SET released_at = NULL
	`, int64(999), compliance_models.LegalHoldTargetPost, ds.Posts[0].ID, ds.Posts[0].ID, "Réquisition Parquet", "REQ-2026-5001", ds.PrimaryUserID, ds.NowMs)
	require.NoError(b, err)

	r := gin.New()
	r.POST("/admin/gdpr/legal-hold/release", func(c *gin.Context) {
		c.Set("userID", ds.PrimaryUserID)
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
		b.StopTimer()
		_, _ = env.Postgres.ExecContext(ctx, `UPDATE moderation.legal_holds SET released_at = NULL WHERE id = $1`, int64(999))
		b.StartTimer()
		doBenchJSONRequest(b, r, http.MethodPost, "/admin/gdpr/legal-hold/release", payload)
	}
}
