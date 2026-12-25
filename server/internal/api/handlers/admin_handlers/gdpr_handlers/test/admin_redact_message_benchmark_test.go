package gdpr_handlers_benchmark_test

import (
	"context"
	"net/http"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/stretchr/testify/require"
)

func BenchmarkAdminRedactMessageHandler(b *testing.B) {
	env := test.SetupRealBenchEnvTB(b)
	ctx := context.Background()
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	env.SeedRealDataset(b, ctx, ds)

	_, err := env.Postgres.ExecContext(ctx, `
		INSERT INTO messaging.conversations (id, type, title, description, state, settings, created_at, updated_at)
		VALUES ($1, 0, 'gdpr-bench', '', 0, '{}', $2, $2)
		ON CONFLICT (id) DO NOTHING
	`, int64(10), ds.NowMs)
	require.NoError(b, err)
	_, err = env.Postgres.ExecContext(ctx, `
		INSERT INTO messaging.messages (id, conversation_id, sender_id, message_type, content, created_at, updated_at)
		VALUES ($1, $2, $3, 0, 'gdpr bench message', $4, $4)
		ON CONFLICT (id) DO NOTHING
	`, int64(20), int64(10), ds.PrimaryUserID, ds.NowMs)
	require.NoError(b, err)

	runGDPRBench(b, setupGDPRBenchRouter(1), http.MethodPost, "/admin/gdpr/redact-message", []byte(`{"conversation_id":10,"message_id":20,"legal_basis_ref":"DPO-ART17-1","redact_mode":"REDACT_CONTENT","purge_attachments":false}`))
}
