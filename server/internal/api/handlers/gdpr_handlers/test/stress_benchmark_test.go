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

func runStressGDPRRoute(b *testing.B, mode, method, path string, payload []byte) {
	b.Helper()
	env := test.SetupRealBenchEnvTB(b)
	ctx := context.Background()
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	env.SeedRealDataset(b, ctx, ds)
	userID := ds.PrimaryUserID
	seedGDPRUserPassword(b, ctx, env, userID)

	if mode == test.StressModePostgres {
		require.NoError(b, env.CleanMongo(ctx))
	}

	r := setupGDPRBenchRouter(userID)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if path == "/users/me" && method == http.MethodDelete {
			b.StopTimer()
			_, err := env.Postgres.ExecContext(ctx, `DELETE FROM compliance.erasure_requests WHERE user_id = $1`, userID)
			require.NoError(b, err)
			b.StartTimer()
		} else if path == "/users/me/cancel-deletion" {
			b.StopTimer()
			seedActiveErasureRequest(b, ctx, env, 770000+int64(i), userID, ds.NowMs)
			b.StartTimer()
		}
		test.ResetL1ForFallback(b, mode, nil)
		var req *http.Request
		if payload != nil {
			req = httptest.NewRequest(method, path, bytes.NewReader(payload))
			req.Header.Set("Content-Type", "application/json")
		} else {
			req = httptest.NewRequest(method, path, nil)
		}
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code < 200 || w.Code >= 300 {
			b.Fatalf("[%s] expected 2xx for %s %s, got %d: %s", mode, method, path, w.Code, w.Body.String())
		}
	}
}

func BenchmarkStressRequestAccountDeletion_Redis(b *testing.B) {
	runStressGDPRRoute(b, test.StressModeRedis, http.MethodDelete, "/users/me", []byte(`{"password_hash":"pw-hash-ok","acknowledge_dm_retention":true}`))
}
func BenchmarkStressRequestAccountDeletion_Mongo(b *testing.B) {
	runStressGDPRRoute(b, test.StressModeMongo, http.MethodDelete, "/users/me", []byte(`{"password_hash":"pw-hash-ok","acknowledge_dm_retention":true}`))
}
func BenchmarkStressRequestAccountDeletion_Postgres(b *testing.B) {
	runStressGDPRRoute(b, test.StressModePostgres, http.MethodDelete, "/users/me", []byte(`{"password_hash":"pw-hash-ok","acknowledge_dm_retention":true}`))
}

func BenchmarkStressCancelAccountDeletion_Redis(b *testing.B) {
	runStressGDPRRoute(b, test.StressModeRedis, http.MethodPost, "/users/me/cancel-deletion", nil)
}
func BenchmarkStressCancelAccountDeletion_Mongo(b *testing.B) {
	runStressGDPRRoute(b, test.StressModeMongo, http.MethodPost, "/users/me/cancel-deletion", nil)
}
func BenchmarkStressCancelAccountDeletion_Postgres(b *testing.B) {
	runStressGDPRRoute(b, test.StressModePostgres, http.MethodPost, "/users/me/cancel-deletion", nil)
}

func BenchmarkStressGetDeletionStatus_Redis(b *testing.B) {
	runStressGDPRRoute(b, test.StressModeRedis, http.MethodGet, "/users/me/deletion-status", nil)
}
func BenchmarkStressGetDeletionStatus_Mongo(b *testing.B) {
	runStressGDPRRoute(b, test.StressModeMongo, http.MethodGet, "/users/me/deletion-status", nil)
}
func BenchmarkStressGetDeletionStatus_Postgres(b *testing.B) {
	runStressGDPRRoute(b, test.StressModePostgres, http.MethodGet, "/users/me/deletion-status", nil)
}

func stressGDPRBenchmarks() []test.StressBenchEntry {
	const vol = "500 users"
	return []test.StressBenchEntry{
		{Name: "BenchmarkStressRequestAccountDeletion_Redis", Route: "DELETE /users/me", Mode: test.StressModeRedis, Volume: vol, Fn: BenchmarkStressRequestAccountDeletion_Redis},
		{Name: "BenchmarkStressRequestAccountDeletion_Mongo", Route: "DELETE /users/me", Mode: test.StressModeMongo, Volume: vol, Fn: BenchmarkStressRequestAccountDeletion_Mongo},
		{Name: "BenchmarkStressRequestAccountDeletion_Postgres", Route: "DELETE /users/me", Mode: test.StressModePostgres, Volume: vol, Fn: BenchmarkStressRequestAccountDeletion_Postgres},

		{Name: "BenchmarkStressCancelAccountDeletion_Redis", Route: "POST /users/me/cancel-deletion", Mode: test.StressModeRedis, Volume: vol, Fn: BenchmarkStressCancelAccountDeletion_Redis},
		{Name: "BenchmarkStressCancelAccountDeletion_Mongo", Route: "POST /users/me/cancel-deletion", Mode: test.StressModeMongo, Volume: vol, Fn: BenchmarkStressCancelAccountDeletion_Mongo},
		{Name: "BenchmarkStressCancelAccountDeletion_Postgres", Route: "POST /users/me/cancel-deletion", Mode: test.StressModePostgres, Volume: vol, Fn: BenchmarkStressCancelAccountDeletion_Postgres},

		{Name: "BenchmarkStressGetDeletionStatus_Redis", Route: "GET /users/me/deletion-status", Mode: test.StressModeRedis, Volume: vol, Fn: BenchmarkStressGetDeletionStatus_Redis},
		{Name: "BenchmarkStressGetDeletionStatus_Mongo", Route: "GET /users/me/deletion-status", Mode: test.StressModeMongo, Volume: vol, Fn: BenchmarkStressGetDeletionStatus_Mongo},
		{Name: "BenchmarkStressGetDeletionStatus_Postgres", Route: "GET /users/me/deletion-status", Mode: test.StressModePostgres, Volume: vol, Fn: BenchmarkStressGetDeletionStatus_Postgres},
	}
}
