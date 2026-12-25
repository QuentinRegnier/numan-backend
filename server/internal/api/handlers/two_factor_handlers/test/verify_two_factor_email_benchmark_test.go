package two_factor_handlers_benchmark_test

import (
	"bytes"
	"context"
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

func BenchmarkVerifyTwoFactorEmailHandler(b *testing.B) {
	b.Setenv("JWT_SECRET", "bench-jwt-secret-2fa-email")
	gin.SetMode(gin.TestMode)
	_ = pkg.InitSnowflake(1)
	env := test.SetupRealBenchEnvTB(b)
	ctx := context.Background()
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	env.SeedRealDataset(b, ctx, ds)
	userID := ds.PrimaryUserID
	seedBenchTwoFactorUser(b, ctx, env, userID, "$2a$10$hash", "", variables.TwoFactorBitEmail)

	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("trace_id", "bench-2fa-verify-email")
		c.Next()
	})
	r.POST("/verify-2fa/email", two_factor_handlers.VerifyTwoFactorEmailHandler)

	sess := auth_models.PreAuthSession{
		Token:            "bench-email-1",
		Flow:             "login",
		UserID:           userID,
		Method:           variables.TwoFactorMethodEmail,
		AvailableMethods: []int{variables.TwoFactorMethodEmail},
		CodeHash:         security.HashEmailOTP("123456"),
		LoginData:        auth_models.LoginInput{FirebaseInstallationID: "fid-bench-email"},
		IPAddresses:      []string{"127.0.0.1"},
		CreatedAt:        domain.NowMillis(),
	}
	body := []byte(`{"pre_auth_token":"bench-email-1","code":"123456"}`)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		if err := cache_service.SavePreAuthSession(ctx, sess); err != nil {
			b.Fatalf("re-seed preauth: %v", err)
		}
		b.StartTimer()

		req := httptest.NewRequest(http.MethodPost, "/verify-2fa/email", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
		}
	}
}
