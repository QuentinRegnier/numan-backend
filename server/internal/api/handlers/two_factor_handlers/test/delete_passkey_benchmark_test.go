package two_factor_handlers_benchmark_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuentinRegnier/numan-backend/server/internal/api/handlers/two_factor_handlers"
	"github.com/QuentinRegnier/numan-backend/server/internal/infrastructure/test"
	"github.com/QuentinRegnier/numan-backend/server/internal/variables"
	"github.com/gin-gonic/gin"
)

func BenchmarkDeletePasskeyHandler(b *testing.B) {
	gin.SetMode(gin.TestMode)
	env := test.SetupRealBenchEnvTB(b)
	ctx := context.Background()
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	env.SeedRealDataset(b, ctx, ds)
	userID := ds.PrimaryUserID
	seedBenchTwoFactorUser(b, ctx, env, userID, "$2a$10$hash", "", variables.TwoFactorBitPasskey)

	pub, _, err := ed25519.GenerateKey(nil)
	if err != nil {
		b.Fatalf("generate ed25519 key: %v", err)
	}

	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("trace_id", "bench-2fa-delete-pk")
		c.Set("userID", userID)
		c.Next()
	})
	r.DELETE("/auth/passkeys", two_factor_handlers.DeletePasskeyHandler)

	body := []byte(`{"passkey_id":5001}`)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		seedBenchPasskey(b, 5001, userID, "cred-bench-del", pub, 1)
		b.StartTimer()

		req := httptest.NewRequest(http.MethodDelete, "/auth/passkeys", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
		}
	}
}
