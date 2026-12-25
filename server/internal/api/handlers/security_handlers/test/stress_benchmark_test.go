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
	"go.mongodb.org/mongo-driver/bson"
)

const stressSecuritySessionsCount = 50

func seedBackgroundSessionsL1(ctx context.Context, userID int64, count int, now, exp int64) {
	for i := 1; i < count; i++ {
		_ = cache_service.SetSessionInCache(ctx, auth_models.SessionsPayload{
			ID:                     int64(9300 + i),
			UserID:                 userID,
			FirebaseInstallationID: fmt.Sprintf("fid-bg-%d", i),
			MasterToken:            fmt.Sprintf("master-bg-%d", i),
			CurrentSecret:          fmt.Sprintf("secret-bg-%d", i),
			LastSecret:             fmt.Sprintf("prev-bg-%d", i),
			ExpiresAt:              exp,
			CreatedAt:              now - int64(i)*1000,
		})
	}
}

func seedSecuritySessionDB(b *testing.B, ctx context.Context, env *test.RealBenchEnv, sess auth_models.SessionsPayload) {
	b.Helper()
	_, err := env.Postgres.ExecContext(ctx, `
		INSERT INTO auth.sessions (id, user_id, master_token, firebase_installation_id, device_info, ip_history, current_secret, last_secret, created_at, expires_at)
		VALUES ($1, $2, $3, $4, '{}'::jsonb, '{127.0.0.1}'::inet[], $5, $6, $7, $8)
		ON CONFLICT (id) DO NOTHING
	`, sess.ID, sess.UserID, sess.MasterToken, sess.FirebaseInstallationID, sess.CurrentSecret, sess.LastSecret, sess.CreatedAt, sess.ExpiresAt)
	require.NoError(b, err)

	_, err = env.MongoDB.Collection("auth.sessions").InsertOne(ctx, bson.D{
		{Key: "id", Value: sess.ID},
		{Key: "user_id", Value: sess.UserID},
		{Key: "firebase_installation_id", Value: sess.FirebaseInstallationID},
		{Key: "master_token", Value: sess.MasterToken},
		{Key: "current_secret", Value: sess.CurrentSecret},
		{Key: "last_secret", Value: sess.LastSecret},
		{Key: "expires_at", Value: sess.ExpiresAt},
		{Key: "created_at", Value: sess.CreatedAt},
	})
	require.NoError(b, err)
}

func runStressRefreshJWT(b *testing.B, mode string) {
	b.Helper()
	b.Setenv("JWT_SECRET", "bench-jwt-secret-security-stress")
	gin.SetMode(gin.TestMode)
	_ = pkg.InitSnowflake(1)

	env := test.SetupRealBenchEnvTB(b)
	ctx := context.Background()
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	env.SeedRealDataset(b, ctx, ds)

	userID := ds.PrimaryUserID
	const (
		deviceID      = "fid-stress-jwt-1"
		masterToken   = "master-stress-jwt-1"
		currentSecret = "secret-stress-jwt-1"
	)
	oldJWT, err := pkg.GenerateToken(userID, deviceID, 3600)
	if err != nil {
		b.Fatalf("generate token failed: %v", err)
	}

	now := ds.NowTime
	exp := now.Add(24 * time.Hour)
	nowMs := domain.TimeToMillis(now)
	expMs := domain.TimeToMillis(exp)

	sess := auth_models.SessionsPayload{
		ID:                     9201,
		UserID:                 userID,
		FirebaseInstallationID: deviceID,
		MasterToken:            masterToken,
		CurrentSecret:          currentSecret,
		LastSecret:             "prev-secret-0",
		ExpiresAt:              expMs,
		CreatedAt:              nowMs,
	}
	seedSecuritySessionDB(b, ctx, env, sess)

	switch mode {
	case test.StressModeRedis:
		seedBackgroundSessionsL1(ctx, userID, stressSecuritySessionsCount, nowMs, expMs)
	case test.StressModePostgres:
		require.NoError(b, env.CleanMongo(ctx))
	}

	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("trace_id", "stress-refresh-jwt-"+mode)
		c.Next()
	})
	r.POST("/refresh/jwt", security_handlers.RefreshJWT)

	body := []byte(`{}`)
	ts := fmt.Sprintf("%d", domain.TimeToSeconds(now))
	dummyReq := httptest.NewRequest(http.MethodPost, "/refresh/jwt", bytes.NewReader(body))
	sig := signBenchReq(dummyReq, body, ts, currentSecret)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if mode == test.StressModeRedis {
			b.StopTimer()
			if err := cache_service.SetSessionInCache(ctx, sess); err != nil {
				b.Fatalf("re-seed session failed: %v", err)
			}
			b.StartTimer()
		} else {
			test.ResetL1ForFallback(b, mode, nil)
		}

		req := httptest.NewRequest(http.MethodPost, "/refresh/jwt", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+oldJWT)
		req.Header.Set("X-Secret", currentSecret)
		req.Header.Set("X-Timestamp", ts)
		req.Header.Set("X-Signature", sig)

		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		expectedStatus := http.StatusOK
		if mode == test.StressModePostgres {
			// FuncLoadSession (L3) intentionally omits ephemeral ratchet secrets (CurrentSecret = ""),
			// so RotateRatchetWithBatch rejects the L3-only fallback with 403.
			expectedStatus = http.StatusForbidden
		}
		if w.Code != expectedStatus {
			b.Fatalf("expected %d in mode %s, got %d: %s", expectedStatus, mode, w.Code, w.Body.String())
		}
	}
}

func runStressRefreshMaster(b *testing.B, mode string) {
	b.Helper()
	b.Setenv("JWT_SECRET", "bench-jwt-secret-security-stress")
	gin.SetMode(gin.TestMode)
	_ = pkg.InitSnowflake(1)

	env := test.SetupRealBenchEnvTB(b)
	ctx := context.Background()
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	env.SeedRealDataset(b, ctx, ds)

	userID := ds.PrimaryUserID
	const (
		deviceID      = "fid-stress-master-1"
		masterToken   = "master-stress-token-1"
		currentSecret = "secret-stress-master-1"
	)

	now := ds.NowTime
	exp := now.Add(24 * time.Hour)
	nowMs := domain.TimeToMillis(now)
	expMs := domain.TimeToMillis(exp)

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
	seedSecuritySessionDB(b, ctx, env, sess)

	switch mode {
	case test.StressModeRedis:
		seedBackgroundSessionsL1(ctx, userID, stressSecuritySessionsCount, nowMs, expMs)
	case test.StressModePostgres:
		require.NoError(b, env.CleanMongo(ctx))
	}

	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("trace_id", "stress-refresh-master-"+mode)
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
		if mode == test.StressModeRedis {
			b.StopTimer()
			if err := cache_service.SetSessionInCache(ctx, sess); err != nil {
				b.Fatalf("re-seed session failed: %v", err)
			}
			b.StartTimer()
		} else {
			test.ResetL1ForFallback(b, mode, nil)
		}

		req := httptest.NewRequest(http.MethodPost, "/refresh/master", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Timestamp", ts)
		req.Header.Set("X-Signature", sig)

		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("expected 200 in mode %s, got %d: %s", mode, w.Code, w.Body.String())
		}
	}
}

func BenchmarkStressRefreshJWT_Redis(b *testing.B) {
	runStressRefreshJWT(b, test.StressModeRedis)
}
func BenchmarkStressRefreshJWT_Mongo(b *testing.B) {
	runStressRefreshJWT(b, test.StressModeMongo)
}
func BenchmarkStressRefreshJWT_Postgres(b *testing.B) {
	runStressRefreshJWT(b, test.StressModePostgres)
}

func BenchmarkStressRefreshMaster_Redis(b *testing.B) {
	runStressRefreshMaster(b, test.StressModeRedis)
}
func BenchmarkStressRefreshMaster_Mongo(b *testing.B) {
	runStressRefreshMaster(b, test.StressModeMongo)
}
func BenchmarkStressRefreshMaster_Postgres(b *testing.B) {
	runStressRefreshMaster(b, test.StressModePostgres)
}

func stressSecurityBenchmarks() []test.StressBenchEntry {
	vol := fmt.Sprintf("%d sessions", stressSecuritySessionsCount)
	return []test.StressBenchEntry{
		{Name: "BenchmarkStressRefreshJWT_Redis", Route: "POST /refresh/jwt", Mode: test.StressModeRedis, Volume: vol, Fn: BenchmarkStressRefreshJWT_Redis},
		{Name: "BenchmarkStressRefreshJWT_Mongo", Route: "POST /refresh/jwt", Mode: test.StressModeMongo, Volume: vol, Fn: BenchmarkStressRefreshJWT_Mongo},
		{Name: "BenchmarkStressRefreshJWT_Postgres", Route: "POST /refresh/jwt", Mode: test.StressModePostgres, Volume: vol, Fn: BenchmarkStressRefreshJWT_Postgres},

		{Name: "BenchmarkStressRefreshMaster_Redis", Route: "POST /refresh/master", Mode: test.StressModeRedis, Volume: vol, Fn: BenchmarkStressRefreshMaster_Redis},
		{Name: "BenchmarkStressRefreshMaster_Mongo", Route: "POST /refresh/master", Mode: test.StressModeMongo, Volume: vol, Fn: BenchmarkStressRefreshMaster_Mongo},
		{Name: "BenchmarkStressRefreshMaster_Postgres", Route: "POST /refresh/master", Mode: test.StressModePostgres, Volume: vol, Fn: BenchmarkStressRefreshMaster_Postgres},
	}
}
