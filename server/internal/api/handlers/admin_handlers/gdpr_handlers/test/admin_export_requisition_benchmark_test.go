package gdpr_handlers_benchmark_test

import (
	"context"
	"net/http"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/stretchr/testify/require"
)

func BenchmarkAdminExportRequisitionHandler(b *testing.B) {
	env := test.SetupRealBenchEnvTB(b)
	ctx := context.Background()
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	env.SeedRealDataset(b, ctx, ds)

	_, err := env.Postgres.ExecContext(ctx, `
		INSERT INTO auth.users (id, username, email, password_hash, first_name, last_name, bio, grade, trust_score, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
		ON CONFLICT (id) DO NOTHING
	`, int64(42), "bob", "bob@numan.test", "pw-hash-ok", "Bob", "Martin", "", int64(0), float64(1.0), ds.NowMs, ds.NowMs)
	require.NoError(b, err)

	runGDPRBench(b, setupGDPRBenchRouter(1), http.MethodPost, "/admin/gdpr/requisition/export", []byte(`{"user_id":42,"legal_basis_ref":"REQ-TJ-2026-1"}`))
}
