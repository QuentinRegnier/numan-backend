package gdpr_handlers_benchmark_test

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/gdpr_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

const gdprBenchPasswordHash = "pw-hash-ok"

func seedGDPRUserPassword(b *testing.B, ctx context.Context, env *test.RealBenchEnv, userID int64) {
	b.Helper()
	_, err := env.Postgres.ExecContext(ctx, `UPDATE auth.users SET password_hash = $1 WHERE id = $2`, gdprBenchPasswordHash, userID)
	require.NoError(b, err)
	_, err = env.MongoDB.Collection("auth.users").UpdateOne(ctx, map[string]any{"id": userID}, map[string]any{
		"$set": map[string]any{"password_hash": gdprBenchPasswordHash},
	})
	require.NoError(b, err)
}

func seedActiveErasureRequest(b *testing.B, ctx context.Context, env *test.RealBenchEnv, reqID, userID, nowMs int64) {
	b.Helper()
	_, err := env.Postgres.ExecContext(ctx, `DELETE FROM compliance.erasure_requests WHERE user_id = $1`, userID)
	require.NoError(b, err)
	_, err = env.Postgres.ExecContext(ctx, `
		INSERT INTO compliance.erasure_requests (
			id, user_id, email_sha256, request_type, state, grace_until_ms, requested_by,
			reason, progress_json, report_json, last_error, created_at, updated_at, completed_at
		) VALUES ($1, $2, $3, 1, 'GRACE_PERIOD', $4, $2, '', '{}'::jsonb, '{}'::jsonb, '', $5, $5, NULL)
	`, reqID, userID, strings.Repeat("a", 64), nowMs+86400000, nowMs)
	require.NoError(b, err)
}

func setupGDPRBenchRouter(userID int64) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("userID", userID)
		c.Next()
	})
	r.DELETE("/users/me", gdpr_handlers.RequestAccountDeletionHandler)
	r.POST("/users/me/cancel-deletion", gdpr_handlers.CancelAccountDeletionHandler)
	r.GET("/users/me/deletion-status", gdpr_handlers.GetDeletionStatusHandler)
	return r
}

func runGDPRBench(b *testing.B, r *gin.Engine, method, path string, payload []byte, beforeIter func()) {
	b.Helper()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if beforeIter != nil {
			b.StopTimer()
			beforeIter()
			b.StartTimer()
		}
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
			b.Fatalf("expected 2xx for %s %s, got %d: %s", method, path, w.Code, w.Body.String())
		}
	}
}
