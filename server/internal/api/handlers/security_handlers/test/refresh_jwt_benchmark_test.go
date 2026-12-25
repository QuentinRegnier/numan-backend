package security_handlers_benchmark_test

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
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
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg/security"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/gin-gonic/gin"
)

func signBenchReq(req *http.Request, body []byte, ts, secret string) string {
	contentToSign := security.GetBodyToSign(req, body)
	stringToSign := security.BuildStringToSign(req.Method, req.URL.Path, ts, contentToSign)
	h := hmac.New(sha256.New, []byte(secret))
	_, _ = h.Write([]byte(stringToSign))
	return hex.EncodeToString(h.Sum(nil))
}

func BenchmarkRefreshJWT(b *testing.B) {
	b.Setenv("JWT_SECRET", "bench-jwt-secret-security-handlers")
	gin.SetMode(gin.TestMode)
	_ = pkg.InitSnowflake(1)
	env := test.SetupRealBenchEnvTB(b)
	ctx := context.Background()
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	env.SeedRealDataset(b, ctx, ds)

	userID := ds.PrimaryUserID
	const (
		deviceID      = "fid-bench-jwt-1"
		masterToken   = "master-bench-jwt-1"
		currentSecret = "secret-bench-jwt-1"
	)
	oldJWT, err := pkg.GenerateToken(userID, deviceID, 3600)
	if err != nil {
		b.Fatalf("generate token failed: %v", err)
	}

	now := domain.NowTime().UTC()
	sess := auth_models.SessionsPayload{
		ID:                     9101,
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
		c.Set("trace_id", "bench-refresh-jwt")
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
		b.StopTimer()
		if err := cache_service.SetSessionInCache(ctx, sess); err != nil {
			b.Fatalf("re-seed session failed: %v", err)
		}
		b.StartTimer()

		req := httptest.NewRequest(http.MethodPost, "/refresh/jwt", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+oldJWT)
		req.Header.Set("X-Secret", currentSecret)
		req.Header.Set("X-Timestamp", ts)
		req.Header.Set("X-Signature", sig)

		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
		}
	}
}
