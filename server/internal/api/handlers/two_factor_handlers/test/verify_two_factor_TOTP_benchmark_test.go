package two_factor_handlers_benchmark_test

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/two_factor_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain"
	"github.com/QuentinRegnier/numan-backend/server/internal/domain/models/auth_models"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg"
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg/security"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/gin-gonic/gin"
)

func BenchmarkVerifyTwoFactorTOTPHandler(b *testing.B) {
	b.Setenv("JWT_SECRET", "bench-jwt-secret-2fa-totp")
	gin.SetMode(gin.TestMode)
	_ = pkg.InitSnowflake(1)
	env := test.SetupRealBenchEnvTB(b)
	ctx := context.Background()
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	env.SeedRealDataset(b, ctx, ds)
	userID := ds.PrimaryUserID

	secret, err := security.GenerateTOTPSecret()
	if err != nil {
		b.Fatalf("generate totp secret: %v", err)
	}
	code := generateBenchTOTPCode(b, secret, domain.NowTime())
	seedBenchTwoFactorUser(b, ctx, env, userID, "$2a$10$hash", secret, variables.TwoFactorBitTOTP)

	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("trace_id", "bench-2fa-verify-totp")
		c.Next()
	})
	r.POST("/verify-2fa/totp", two_factor_handlers.VerifyTwoFactorTOTPHandler)

	sess := auth_models.PreAuthSession{
		Token:            "bench-totp-1",
		Flow:             "login",
		UserID:           userID,
		Method:           variables.TwoFactorMethodTOTP,
		AvailableMethods: []int{variables.TwoFactorMethodTOTP},
		TempTOTPSecret:   secret,
		LoginData:        auth_models.LoginInput{FirebaseInstallationID: "fid-bench-totp"},
		IPAddresses:      []string{"127.0.0.1"},
		CreatedAt:        domain.NowMillis(),
	}
	body := []byte(fmt.Sprintf(`{"pre_auth_token":"bench-totp-1","code":"%s"}`, code))

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		_ = env.FlushRedis(ctx)
		if err := cache_service.SavePreAuthSession(ctx, sess); err != nil {
			b.Fatalf("re-seed preauth: %v", err)
		}
		b.StartTimer()

		req := httptest.NewRequest(http.MethodPost, "/verify-2fa/totp", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
		}
	}
}
