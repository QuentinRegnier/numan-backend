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
	"github.com/QuentinRegnier/numan-backend/server/internal/service/cache_service"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/gin-gonic/gin"
)

func BenchmarkSendTwoFactorEmailCodeHandler(b *testing.B) {
	gin.SetMode(gin.TestMode)
	test.SetupTestRedisTB(b)
	_, dbCleanup := test.SetupMockDB(&testing.T{}, mockBenchTwoFactorDBQuery(42, "alice", "alice@example.com", "$2a$10$hash", "", variables.TwoFactorBitEmail), nil)
	b.Cleanup(dbCleanup)

	ctx := context.Background()
	if err := cache_service.SavePreAuthSession(ctx, auth_models.PreAuthSession{
		Token:            "bench-send-email-1",
		Flow:             "login",
		UserID:           42,
		Method:           variables.TwoFactorMethodEmail,
		AvailableMethods: []int{variables.TwoFactorMethodEmail},
		CreatedAt:        domain.NowMillis(),
	}); err != nil {
		b.Fatalf("seed preauth: %v", err)
	}

	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("trace_id", "bench-2fa-send-email")
		c.Next()
	})
	r.POST("/verify-2fa/email/send", two_factor_handlers.SendTwoFactorEmailCodeHandler)

	body := []byte(`{"pre_auth_token":"bench-send-email-1"}`)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		req := httptest.NewRequest(http.MethodPost, "/verify-2fa/email/send", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
		}
	}
}
