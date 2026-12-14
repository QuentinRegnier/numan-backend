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
	test.SetupTestRedisTB(b)

	secret, err := security.GenerateTOTPSecret()
	if err != nil {
		b.Fatalf("generate totp secret: %v", err)
	}
	code := generateBenchTOTPCode(b, secret, domain.NowTime())

	_, dbCleanup := test.SetupMockDB(&testing.T{}, mockBenchTwoFactorDBQuery(42, "alice", "alice@example.com", "$2a$10$hash", secret, variables.TwoFactorBitTOTP), nil)
	b.Cleanup(dbCleanup)

	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("trace_id", "bench-2fa-verify-totp")
		c.Next()
	})
	r.POST("/verify-2fa/totp", two_factor_handlers.VerifyTwoFactorTOTPHandler)

	ctx := context.Background()
	sess := auth_models.PreAuthSession{
		Token:            "bench-totp-1",
		Flow:             "login",
		UserID:           42,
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
		sess.UserID = int64(10000 + i)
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
