package security_handlers_benchmark_test

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/security_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/auth_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func BenchmarkRefreshMaster(b *testing.B) {
	b.Setenv("JWT_SECRET", "bench-jwt-secret-security-handlers")
	gin.SetMode(gin.TestMode)
	_ = pkg.InitSnowflake(1)
	env := test.SetupRealBenchEnvTB(b)
	ctx := context.Background()
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	env.SeedRealDataset(b, ctx, ds)

	userID := ds.PrimaryUserID
	const (
		deviceID      = "fid-bench-master-1"
		masterToken   = "master-bench-token-1"
		currentSecret = "secret-bench-master-1"
	)

	now := domain.NowTime().UTC()
	expMs := domain.TimeToMillis(now.Add(24 * time.Hour))
	nowMs := domain.TimeToMillis(now)

	_, err := env.Postgres.ExecContext(ctx, `
		INSERT INTO auth.sessions (id, user_id, master_token, firebase_installation_id, device_info, ip_history, current_secret, last_secret, created_at, expires_at)
		VALUES ($1, $2, $3, $4, '{}'::jsonb, '{}'::inet[], $5, $6, $7, $8)
		ON CONFLICT (id) DO NOTHING
	`, int64(9102), userID, masterToken, deviceID, currentSecret, "prev-secret-0", nowMs, expMs)
	require.NoError(b, err)

	sess := auth_models.SessionsPayload{
		ID:                     9102,
		UserID:                 userID,
		FirebaseInstallationID: deviceID,
		MasterToken:            masterToken,
		CurrentSecret:          currentSecret,
		LastSecret:             "prev-secret-0",
		ExpiresAt:              expMs,
		CreatedAt:              nowMs,
	}

	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("trace_id", "bench-refresh-master")
		c.Next()
	})
	r.POST("/refresh/master", security_handlers.RefreshMaster)

	body := []byte(fmt.Sprintf(`{"id_user":%d,"master_token":"%s","username":"%s"}`, userID, masterToken, ds.Users[0].Lite.Username))
	ts := fmt.Sprintf("%d", domain.TimeToSeconds(now))
	dummyReq := httptest.NewRequest(http.MethodPost, "/refresh/master", bytes.NewReader(body))
	sig := signBenchReq(dummyReq, body, ts, masterToken)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		if err := cache_service.SetSessionInCache(ctx, sess); err != nil {
			b.Fatalf("re-seed session failed: %v", err)
		}
		b.StartTimer()

		req := httptest.NewRequest(http.MethodPost, "/refresh/master", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Timestamp", ts)
		req.Header.Set("X-Signature", sig)

		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
		}
	}
}
