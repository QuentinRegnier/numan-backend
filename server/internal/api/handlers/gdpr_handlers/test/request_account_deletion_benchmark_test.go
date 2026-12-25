package gdpr_handlers_benchmark_test

import (
	"context"
	"net/http"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/stretchr/testify/require"
)

func BenchmarkRequestAccountDeletionHandler(b *testing.B) {
	env := test.SetupRealBenchEnvTB(b)
	ctx := context.Background()
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	env.SeedRealDataset(b, ctx, ds)
	userID := ds.PrimaryUserID
	seedGDPRUserPassword(b, ctx, env, userID)

	runGDPRBench(b, setupGDPRBenchRouter(userID), http.MethodDelete, "/users/me", []byte(`{"password_hash":"pw-hash-ok","acknowledge_dm_retention":true}`), func() {
		_, err := env.Postgres.ExecContext(ctx, `DELETE FROM compliance.erasure_requests WHERE user_id = $1`, userID)
		require.NoError(b, err)
	})
}
