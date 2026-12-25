package gdpr_handlers_benchmark_test

import (
	"context"
	"net/http"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
)

func BenchmarkGetDeletionStatusHandler(b *testing.B) {
	env := test.SetupRealBenchEnvTB(b)
	ctx := context.Background()
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	env.SeedRealDataset(b, ctx, ds)

	runGDPRBench(b, setupGDPRBenchRouter(ds.PrimaryUserID), http.MethodGet, "/users/me/deletion-status", nil, nil)
}
