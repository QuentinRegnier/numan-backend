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
	"github.com/QuentinRegnier/numan-backend/server/internal/pkg/security"
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/gin-gonic/gin"
)

func BenchmarkConfirmTwoFactorSetupHandler(b *testing.B) {
	gin.SetMode(gin.TestMode)
	test.SetupTestRedisTB(b)
	_, dbCleanup := test.SetupMockDB(&testing.T{}, mockBenchTwoFactorDBQuery(42, "alice", "alice@example.com", "$2a$10$hash", "", 0), nil)
	b.Cleanup(dbCleanup)

	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("trace_id", "bench-2fa-confirm")
		c.Set("userID", int64(42))
		c.Next()
	})
	r.POST("/auth/2fa/confirm", two_factor_handlers.ConfirmTwoFactorSetupHandler)

	ctx := context.Background()
	sess := auth_models.PreAuthSession{
		Token:     "bench-setup-confirm-1",
		Flow:      "setup",
		UserID:    42,
		Method:    variables.TwoFactorMethodEmail,
		CodeHash:  security.HashEmailOTP("654321"),
		CreatedAt: domain.NowMillis(),
	}
	body := []byte(`{"setup_token":"bench-setup-confirm-1","code":"654321"}`)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		if err := cache_service.SavePreAuthSession(ctx, sess); err != nil {
			b.Fatalf("re-seed preauth: %v", err)
		}
		b.StartTimer()

		req := httptest.NewRequest(http.MethodPost, "/auth/2fa/confirm", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
		}
	}
}
