package gdpr_handlers_benchmark_test

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/stretchr/testify/require"
)

func BenchmarkAdminForceErasureHandler(b *testing.B) {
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

	r := setupGDPRBenchRouter(1)
	payload := []byte(`{"user_id":42,"legal_basis_ref":"CNIL-2026-1"}`)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		_, _ = env.Postgres.ExecContext(ctx, `DELETE FROM compliance.erasure_requests WHERE user_id = $1`, int64(42))
		_, _ = env.Postgres.ExecContext(ctx, `UPDATE auth.users SET desactivated = false WHERE id = $1`, int64(42))
		b.StartTimer()
		req := httptest.NewRequest(http.MethodPost, "/admin/gdpr/erasure", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code < 200 || w.Code >= 300 {
			b.Fatalf("expected 2xx for POST /admin/gdpr/erasure, got %d: %s", w.Code, w.Body.String())
		}
	}
}
