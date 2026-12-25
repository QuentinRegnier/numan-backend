package gdpr_handlers_benchmark_test

import (
	"context"
	"net/http"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
)

func BenchmarkCancelAccountDeletionHandler(b *testing.B) {
	env := test.SetupRealBenchEnvTB(b)
	ctx := context.Background()
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	env.SeedRealDataset(b, ctx, ds)
	userID := ds.PrimaryUserID
	seedGDPRUserPassword(b, ctx, env, userID)

	seq := int64(770000)
	runGDPRBench(b, setupGDPRBenchRouter(userID), http.MethodPost, "/users/me/cancel-deletion", nil, func() {
		seq++
		seedActiveErasureRequest(b, ctx, env, seq, userID, ds.NowMs)
	})
}
