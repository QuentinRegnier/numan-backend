package two_factor_handlers_benchmark_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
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

func BenchmarkVerifyTwoFactorPasskeyHandler(b *testing.B) {
	b.Setenv("JWT_SECRET", "bench-jwt-secret-2fa-passkey")
	gin.SetMode(gin.TestMode)
	_ = pkg.InitSnowflake(1)
	env := test.SetupRealBenchEnvTB(b)
	ctx := context.Background()
	ds := test.NewStressDataset(test.DefaultStressDatasetConfig())
	env.SeedRealDataset(b, ctx, ds)
	userID := ds.PrimaryUserID
	seedBenchTwoFactorUser(b, ctx, env, userID, "$2a$10$hash", "", variables.TwoFactorBitPasskey)

	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		b.Fatalf("generate ed25519 key: %v", err)
	}
	challenge, err := security.GenerateWebAuthnChallenge()
	if err != nil {
		b.Fatalf("generate challenge: %v", err)
	}
	clientData, authData, sig := buildBenchPasskeyAssertion(b, priv, challenge, 2)
	body, err := json.Marshal(map[string]any{
		"pre_auth_token": "bench-pk-1",
		"passkey_assertion": map[string]any{
			"credential_id":      "cred-bench-login",
			"client_data_json":   clientData,
			"authenticator_data": authData,
			"signature":          sig,
		},
	})
	if err != nil {
		b.Fatalf("marshal payload: %v", err)
	}

	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("trace_id", "bench-2fa-verify-pk")
		c.Next()
	})
	r.POST("/verify-2fa/passkey", two_factor_handlers.VerifyTwoFactorPasskeyHandler)

	sess := auth_models.PreAuthSession{
		Token:             "bench-pk-1",
		Flow:              "login",
		UserID:            userID,
		Method:            variables.TwoFactorMethodPasskey,
		AvailableMethods:  []int{variables.TwoFactorMethodPasskey},
		WebAuthnChallenge: challenge,
		LoginData:         auth_models.LoginInput{FirebaseInstallationID: "fid-bench-pk"},
		IPAddresses:       []string{"127.0.0.1"},
		CreatedAt:         domain.NowMillis(),
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		seedBenchPasskey(b, 5010, userID, "cred-bench-login", pub, 1)
		if err := cache_service.SavePreAuthSession(ctx, sess); err != nil {
			b.Fatalf("re-seed preauth: %v", err)
		}
		b.StartTimer()

		req := httptest.NewRequest(http.MethodPost, "/verify-2fa/passkey", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
		}
	}
}
