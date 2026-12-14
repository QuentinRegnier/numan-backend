package security_handlers_benchmark_test

import (
	"bytes"
	"context"
	"database/sql/driver"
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
)

func BenchmarkRefreshMaster(b *testing.B) {
	b.Setenv("JWT_SECRET", "bench-jwt-secret-security-handlers")
	gin.SetMode(gin.TestMode)
	_ = pkg.InitSnowflake(1)
	test.SetupTestRedisTB(b)

	const (
		userID        = int64(7002)
		deviceID      = "fid-bench-master-1"
		masterToken   = "master-bench-token-1"
		currentSecret = "secret-bench-master-1"
	)

	now := domain.NowTime().UTC()
	_, dbCleanup := test.SetupMockDB(&testing.T{}, func(query string, args []driver.NamedValue) (driver.Rows, error) {
		return test.NewMockRows(
			[]string{"id", "user_id", "master_token", "firebase_installation_id", "device_info", "ip_history", "created_at", "expires_at"},
			[][]driver.Value{{
				int64(9102), userID, masterToken, deviceID, []byte(`{}`), `{}`,
				domain.TimeToMillis(now), domain.TimeToMillis(now.Add(24 * time.Hour)),
			}},
		), nil
	}, nil)
	b.Cleanup(dbCleanup)

	sess := auth_models.SessionsPayload{
		ID:                     9102,
		UserID:                 userID,
		FirebaseInstallationID: deviceID,
		MasterToken:            masterToken,
		CurrentSecret:          currentSecret,
		LastSecret:             "prev-secret-0",
		ExpiresAt:              domain.TimeToMillis(now.Add(24 * time.Hour)),
		CreatedAt:              domain.TimeToMillis(now),
	}

	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("trace_id", "bench-refresh-master")
		c.Next()
	})
	r.POST("/refresh/master", security_handlers.RefreshMaster)

	body := []byte(`{"id_user":7002,"master_token":"master-bench-token-1","username":"alice"}`)
	ts := fmt.Sprintf("%d", domain.TimeToSeconds(now))
	dummyReq := httptest.NewRequest(http.MethodPost, "/refresh/master", bytes.NewReader(body))
	sig := signBenchReq(dummyReq, body, ts, masterToken)
	ctx := context.Background()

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
