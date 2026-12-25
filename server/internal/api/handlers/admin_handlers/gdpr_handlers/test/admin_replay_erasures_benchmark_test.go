package gdpr_handlers_benchmark_test

import (
	"context"
	"net/http"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
)

func BenchmarkAdminReplayErasuresHandler(b *testing.B) {
	env := test.SetupRealBenchEnvTB(b)
	ctx := context.Background()
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	env.SeedRealDataset(b, ctx, ds)

	runGDPRBench(b, setupGDPRBenchRouter(1), http.MethodPost, "/admin/gdpr/replay-erasures", []byte(`{"since_ms":1700000000000,"legal_basis_ref":"DR-2026-1","dry_run":true}`))
}
