package auth_handlers_benchmark_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/auth_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func BenchmarkGetSessionsHandler(b *testing.B) {
	gin.SetMode(gin.TestMode)
	env := test.SetupRealBenchEnvTB(b)
	ctx := context.Background()
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	env.SeedRealDataset(b, ctx, ds)

	now := domain.NowMillis()
	exp := now + int64(24*time.Hour/time.Millisecond)
	_, err := env.Postgres.ExecContext(ctx, `
		INSERT INTO auth.sessions (id, user_id, master_token, firebase_installation_id, device_info, ip_history, created_at, expires_at)
		VALUES ($1, $2, $3, $4, $5::jsonb, $6::inet[], $7, $8)
		ON CONFLICT (id) DO NOTHING
	`, int64(5501), ds.PrimaryUserID, "master-bench-5501", "fid-bench-5501", `{"os":"iOS"}`, `{127.0.0.1}`, now, exp)
	require.NoError(b, err)

	r := gin.New()
	r.GET("/session/get", func(c *gin.Context) {
		c.Set("userID", ds.PrimaryUserID)
		auth_handlers.GetSessionsHandler(c)
	})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		req := httptest.NewRequest(http.MethodGet, "/session/get", nil)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
		}
	}
}
