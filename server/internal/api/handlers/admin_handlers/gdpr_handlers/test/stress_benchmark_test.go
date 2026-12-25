package gdpr_handlers_benchmark_test

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/lite_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/bson"
)

func runStressAdminGDPR(b *testing.B, mode, method, path string, payload []byte) {
	b.Helper()
	env := test.SetupRealBenchEnvTB(b)
	ctx := context.Background()
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	env.SeedRealDataset(b, ctx, ds)

	adminID := int64(1)
	_, err := env.Postgres.ExecContext(ctx, `
		INSERT INTO auth.users (id, username, email, password_hash, first_name, last_name, bio, grade, trust_score, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
		ON CONFLICT (id) DO NOTHING
	`, adminID, "admin_gdpr", "admin_gdpr@numan.test", "pw-hash-ok", "Admin", "GDPR", "", int64(variables.UserGradeAdmin), float64(1.0), ds.NowMs, ds.NowMs)
	require.NoError(b, err)

	_, err = env.MongoDB.Collection("auth.users").InsertOne(ctx, bson.D{
		{Key: "id", Value: adminID},
		{Key: "username", Value: "admin_gdpr"},
		{Key: "email", Value: "admin_gdpr@numan.test"},
		{Key: "grade", Value: int32(variables.UserGradeAdmin)},
		{Key: "created_at", Value: ds.NowMs},
		{Key: "updated_at", Value: ds.NowMs},
	})
	require.NoError(b, err)

	if mode == test.StressModeRedis {
		require.NoError(b, cache_service.UpdateUserLiteInSpeedCache(ctx, lite_models.UserLiteRequest{
			ID:       adminID,
			Username: "admin_gdpr",
			Grade:    variables.UserGradeAdmin,
		}))
	}
	if mode == test.StressModePostgres {
		require.NoError(b, env.CleanMongo(ctx))
	}

	r := setupGDPRBenchRouter(adminID)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		if path == "/admin/gdpr/erasure" {
			_, _ = env.Postgres.ExecContext(ctx, `DELETE FROM compliance.erasure_requests WHERE user_id = $1`, int64(1001))
			_, _ = env.Postgres.ExecContext(ctx, `UPDATE auth.users SET desactivated = false WHERE id = $1`, int64(1001))
		}
		b.StartTimer()
		test.ResetL1ForFallback(b, mode, nil)
		req := httptest.NewRequest(method, path, bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code < 200 || w.Code >= 300 {
			b.Fatalf("[%s] expected 2xx for %s %s, got %d: %s", mode, method, path, w.Code, w.Body.String())
		}
	}
}

func BenchmarkStressAdminForceErasure_Redis(b *testing.B) {
	runStressAdminGDPR(b, test.StressModeRedis, http.MethodPost, "/admin/gdpr/erasure", []byte(`{"user_id":1001,"legal_basis_ref":"CNIL-2026-1"}`))
}
func BenchmarkStressAdminForceErasure_Mongo(b *testing.B) {
	runStressAdminGDPR(b, test.StressModeMongo, http.MethodPost, "/admin/gdpr/erasure", []byte(`{"user_id":1001,"legal_basis_ref":"CNIL-2026-1"}`))
}
func BenchmarkStressAdminForceErasure_Postgres(b *testing.B) {
	runStressAdminGDPR(b, test.StressModePostgres, http.MethodPost, "/admin/gdpr/erasure", []byte(`{"user_id":1001,"legal_basis_ref":"CNIL-2026-1"}`))
}

func BenchmarkStressAdminExportRequisition_Redis(b *testing.B) {
	runStressAdminGDPR(b, test.StressModeRedis, http.MethodPost, "/admin/gdpr/requisition/export", []byte(`{"user_id":1001,"legal_basis_ref":"REQ-TJ-2026-1"}`))
}
func BenchmarkStressAdminExportRequisition_Mongo(b *testing.B) {
	runStressAdminGDPR(b, test.StressModeMongo, http.MethodPost, "/admin/gdpr/requisition/export", []byte(`{"user_id":1001,"legal_basis_ref":"REQ-TJ-2026-1"}`))
}
func BenchmarkStressAdminExportRequisition_Postgres(b *testing.B) {
	runStressAdminGDPR(b, test.StressModePostgres, http.MethodPost, "/admin/gdpr/requisition/export", []byte(`{"user_id":1001,"legal_basis_ref":"REQ-TJ-2026-1"}`))
}

func BenchmarkStressAdminReplayErasures_Redis(b *testing.B) {
	runStressAdminGDPR(b, test.StressModeRedis, http.MethodPost, "/admin/gdpr/replay-erasures", []byte(`{"since_ms":1700000000000,"legal_basis_ref":"DR-2026-1","dry_run":true}`))
}
func BenchmarkStressAdminReplayErasures_Mongo(b *testing.B) {
	runStressAdminGDPR(b, test.StressModeMongo, http.MethodPost, "/admin/gdpr/replay-erasures", []byte(`{"since_ms":1700000000000,"legal_basis_ref":"DR-2026-1","dry_run":true}`))
}
func BenchmarkStressAdminReplayErasures_Postgres(b *testing.B) {
	runStressAdminGDPR(b, test.StressModePostgres, http.MethodPost, "/admin/gdpr/replay-erasures", []byte(`{"since_ms":1700000000000,"legal_basis_ref":"DR-2026-1","dry_run":true}`))
}

func BenchmarkStressAdminRedactMessage_Redis(b *testing.B) {
	runStressAdminGDPR(b, test.StressModeRedis, http.MethodPost, "/admin/gdpr/redact-message", []byte(`{"conversation_id":70001,"message_id":900001,"legal_basis_ref":"DPO-ART17-1","redact_mode":"REDACT_CONTENT","purge_attachments":false}`))
}
func BenchmarkStressAdminRedactMessage_Mongo(b *testing.B) {
	runStressAdminGDPR(b, test.StressModeMongo, http.MethodPost, "/admin/gdpr/redact-message", []byte(`{"conversation_id":70001,"message_id":900001,"legal_basis_ref":"DPO-ART17-1","redact_mode":"REDACT_CONTENT","purge_attachments":false}`))
}
func BenchmarkStressAdminRedactMessage_Postgres(b *testing.B) {
	runStressAdminGDPR(b, test.StressModePostgres, http.MethodPost, "/admin/gdpr/redact-message", []byte(`{"conversation_id":70001,"message_id":900001,"legal_basis_ref":"DPO-ART17-1","redact_mode":"REDACT_CONTENT","purge_attachments":false}`))
}

func stressAdminGDPRBenchmarks() []test.StressBenchEntry {
	const vol = "500 users"
	return []test.StressBenchEntry{
		{Name: "BenchmarkStressAdminForceErasure_Redis", Route: "POST /admin/gdpr/erasure", Mode: test.StressModeRedis, Volume: vol, Fn: BenchmarkStressAdminForceErasure_Redis},
		{Name: "BenchmarkStressAdminForceErasure_Mongo", Route: "POST /admin/gdpr/erasure", Mode: test.StressModeMongo, Volume: vol, Fn: BenchmarkStressAdminForceErasure_Mongo},
		{Name: "BenchmarkStressAdminForceErasure_Postgres", Route: "POST /admin/gdpr/erasure", Mode: test.StressModePostgres, Volume: vol, Fn: BenchmarkStressAdminForceErasure_Postgres},

		{Name: "BenchmarkStressAdminExportRequisition_Redis", Route: "POST /admin/gdpr/requisition/export", Mode: test.StressModeRedis, Volume: vol, Fn: BenchmarkStressAdminExportRequisition_Redis},
		{Name: "BenchmarkStressAdminExportRequisition_Mongo", Route: "POST /admin/gdpr/requisition/export", Mode: test.StressModeMongo, Volume: vol, Fn: BenchmarkStressAdminExportRequisition_Mongo},
		{Name: "BenchmarkStressAdminExportRequisition_Postgres", Route: "POST /admin/gdpr/requisition/export", Mode: test.StressModePostgres, Volume: vol, Fn: BenchmarkStressAdminExportRequisition_Postgres},

		{Name: "BenchmarkStressAdminReplayErasures_Redis", Route: "POST /admin/gdpr/replay-erasures", Mode: test.StressModeRedis, Volume: vol, Fn: BenchmarkStressAdminReplayErasures_Redis},
		{Name: "BenchmarkStressAdminReplayErasures_Mongo", Route: "POST /admin/gdpr/replay-erasures", Mode: test.StressModeMongo, Volume: vol, Fn: BenchmarkStressAdminReplayErasures_Mongo},
		{Name: "BenchmarkStressAdminReplayErasures_Postgres", Route: "POST /admin/gdpr/replay-erasures", Mode: test.StressModePostgres, Volume: vol, Fn: BenchmarkStressAdminReplayErasures_Postgres},

		{Name: "BenchmarkStressAdminRedactMessage_Redis", Route: "POST /admin/gdpr/redact-message", Mode: test.StressModeRedis, Volume: vol, Fn: BenchmarkStressAdminRedactMessage_Redis},
		{Name: "BenchmarkStressAdminRedactMessage_Mongo", Route: "POST /admin/gdpr/redact-message", Mode: test.StressModeMongo, Volume: vol, Fn: BenchmarkStressAdminRedactMessage_Mongo},
		{Name: "BenchmarkStressAdminRedactMessage_Postgres", Route: "POST /admin/gdpr/redact-message", Mode: test.StressModePostgres, Volume: vol, Fn: BenchmarkStressAdminRedactMessage_Postgres},
	}
}
